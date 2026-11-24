package edit

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/tailscale/hujson"
)

const jsonFormat = "JSON document"

// errNotObject wraps ErrLayout: the path goes through a value that is not an object.
var errNotObject = fmt.Errorf("%w: the path goes through a value that is not a JSON object", ErrLayout)

// jsonDoc is a parsed JSON-with-comments document (JWCC: comments and trailing commas).
type jsonDoc struct {
	src  []byte
	root hujson.Value
	nl   string
	unit string
}

func parseJSONC(src []byte) (*jsonDoc, error) {
	root, err := hujson.Parse(src)
	if err != nil {
		return nil, fmt.Errorf("edit: parse JSON: %w", err)
	}

	d := &jsonDoc{src: src, root: root, nl: newline(src)}
	d.unit = d.detectUnit()

	return d, nil
}

// detectUnit returns the indentation one nesting level adds, taken from the first member or
// element that starts its own line; two spaces when there is none.
func (d *jsonDoc) detectUnit() string {
	for v := range d.root.All() {
		first := -1

		switch t := v.Value.(type) {
		case *hujson.Object:
			if len(t.Members) > 0 {
				first = t.Members[0].Name.StartOffset
			}
		case *hujson.Array:
			if len(t.Elements) > 0 {
				first = t.Elements[0].StartOffset
			}
		}

		if first < 0 || !firstOnLine(d.src, first) {
			continue
		}

		outer, inner := indentOf(d.src, v.StartOffset), indentOf(d.src, first)
		if len(inner) > len(outer) && bytes.HasPrefix(inner, outer) {
			return string(inner[len(outer):])
		}
	}

	return "  "
}

// jsonObject is an object in a parsed document: its value (for offsets), its members, and
// whether it sits inside an object written on one line.
type jsonObject struct {
	val    *hujson.Value
	obj    *hujson.Object
	inline bool
}

// walk follows path from the root. It returns the deepest object reached, the depth of the
// path element looked up in it, and that element's member index (-1 when absent).
func (d *jsonDoc) walk(path []string) (at jsonObject, depth, idx int, err error) {
	val := &d.root
	inline := false

	for depth = 0; ; depth++ {
		o, ok := val.Value.(*hujson.Object)
		if !ok {
			return jsonObject{}, depth, -1, errNotObject
		}

		idx = -1

		for i := range o.Members {
			if memberName(&o.Members[i]) != path[depth] {
				continue
			}

			if idx >= 0 {
				return jsonObject{}, depth, -1, fmt.Errorf("%w: %q is defined twice", ErrLayout, path[depth])
			}

			idx = i
		}

		if idx < 0 || depth == len(path)-1 {
			return jsonObject{val: val, obj: o, inline: inline}, depth, idx, nil
		}

		inline = inline || !firstOnLine(d.src, val.EndOffset-1)
		val = &o.Members[idx].Value
	}
}

// jsonSemantic returns the document as a generic object; a blank document is an empty one.
func jsonSemantic(src []byte) (map[string]any, error) {
	if isBlank(src) {
		return map[string]any{}, nil
	}

	v, err := hujson.Parse(src)
	if err != nil {
		return nil, err
	}

	m, ok := fromHuJSON(v).(map[string]any)
	if !ok {
		return nil, errNotObject
	}

	return m, nil
}

func verifyJSON(before, after []byte, path []string, want any, set bool) error {
	b, err := jsonSemantic(before)
	if err != nil {
		return err
	}

	a, err := jsonSemantic(after)
	if err != nil {
		return errBroken(jsonFormat, err)
	}

	return verify(jsonFormat, b, a, path, want, set)
}

// JSONGet returns the value at path (object keys from the root) in a JSON document with
// comments and trailing commas, in canonical form. A path that is absent or goes through a
// value that is not an object is not found.
func JSONGet(src []byte, path ...string) (canonicalValue []byte, found bool, err error) {
	if len(path) == 0 {
		return nil, false, errEmptyPath
	}

	if isBlank(src) {
		return nil, false, nil
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, false, err
	}

	obj, _, idx, err := d.walk(path)

	switch {
	case errors.Is(err, errNotObject):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case idx < 0:
		return nil, false, nil
	}

	return canonical(fromHuJSON(obj.obj.Members[idx].Value)), true, nil
}

// JSONSet sets the value at path (object keys from the root) to value (standard JSON),
// creating missing parent objects. An empty or whitespace-only src is a new document. A new
// member goes after the last member of its object, after that member's same-line comment,
// indented like its siblings; an existing value is replaced in place. A path through a
// value that is not an object is ErrLayout.
func JSONSet(src, value []byte, path ...string) ([]byte, error) {
	if len(path) == 0 {
		return nil, errEmptyPath
	}

	val, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	orig := src
	if isBlank(src) {
		src = []byte("{}" + newline(src))
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, err
	}

	obj, depth, idx, err := d.walk(path)
	if err != nil {
		return nil, err
	}

	want := fromHuJSON(val)

	var splices []splice

	if idx >= 0 {
		if string(canonical(fromHuJSON(obj.obj.Members[idx].Value))) == string(canonical(want)) {
			return orig, nil
		}

		splices = d.replace(obj, idx, val)
	} else {
		if depth < len(path)-1 {
			if val, err = wrapJSON(path[depth+1:], value); err != nil {
				return nil, err
			}
		}

		if splices, err = d.insert(obj, path[depth], val); err != nil {
			return nil, err
		}
	}

	out, err := apply(src, splices)
	if err != nil {
		return nil, err
	}

	if err := verifyJSON(orig, out, path, want, true); err != nil {
		return nil, err
	}

	return out, nil
}

// JSONDelete removes the member at path. An absent path, or one through a value that is not
// an object, leaves src unchanged. Parent objects stay, even when left empty; see
// JSONDeletePrune.
func JSONDelete(src []byte, path ...string) ([]byte, error) {
	if len(path) == 0 {
		return nil, errEmptyPath
	}

	if isBlank(src) {
		return src, nil
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, err
	}

	obj, _, idx, err := d.walk(path)

	switch {
	case errors.Is(err, errNotObject):
		return src, nil
	case err != nil:
		return nil, err
	case idx < 0:
		return src, nil
	}

	splices, err := d.remove(obj, idx)
	if err != nil {
		return nil, err
	}

	out, err := apply(src, splices)
	if err != nil {
		return nil, err
	}

	if err := verifyJSON(src, out, path, nil, false); err != nil {
		return nil, err
	}

	return out, nil
}

// JSONDeletePrune is JSONDelete that also removes each ancestor object on path left empty
// (`{}` with nothing but whitespace inside), and returns an empty document when the root is
// left that way with nothing but whitespace around it. It undoes a JSONSet that created the
// parents, or the file: JSONDeletePrune(JSONSet(empty, v, "env", "X"), "env", "X") is
// empty. Use JSONDelete when a parent or a `{}` document existed before the set.
func JSONDeletePrune(src []byte, path ...string) ([]byte, error) {
	out, err := JSONDelete(src, path...)
	if err != nil {
		return nil, err
	}

	for n := len(path) - 1; n > 0; n-- {
		d, err := parseJSONC(out)
		if err != nil {
			return nil, err
		}

		obj, _, idx, err := d.walk(path[:n])
		if err != nil || idx < 0 {
			break
		}

		if !emptyObject(out, obj.obj.Members[idx].Value) {
			break
		}

		if out, err = JSONDelete(out, path[:n]...); err != nil {
			return nil, err
		}
	}

	if !isBlank(out) && string(bytes.TrimSpace(out)) == "{}" {
		return []byte{}, nil
	}

	return out, nil
}

// emptyObject reports whether v is an object with nothing but whitespace inside.
func emptyObject(src []byte, v hujson.Value) bool {
	o, ok := v.Value.(*hujson.Object)

	return ok && len(o.Members) == 0 && isBlank(src[v.StartOffset+1:v.EndOffset-1])
}

// wrapJSON returns value nested in one object per key: {"k1":{"k2":value}}.
func wrapJSON(keys []string, value []byte) (hujson.Value, error) {
	buf := make([]byte, 0, len(value)+16*len(keys))
	for _, k := range keys {
		buf = append(quote(append(buf, '{'), k, false), ':')
	}

	buf = append(buf, value...)
	buf = append(buf, bytes.Repeat([]byte{'}'}, len(keys))...)

	return parseValue(buf)
}

// skipTrivia returns the offset of the first byte at or after off that is neither
// whitespace nor inside a comment.
func skipTrivia(src []byte, off int) int {
	for off < len(src) {
		switch {
		case src[off] == ' ' || src[off] == '\t' || src[off] == '\r' || src[off] == '\n':
			off++
		case bytes.HasPrefix(src[off:], []byte("//")):
			off = nextLine(src, off)
		case bytes.HasPrefix(src[off:], []byte("/*")):
			end := bytes.Index(src[off+2:], []byte("*/"))
			if end < 0 {
				return len(src)
			}

			off += end + 4
		default:
			return off
		}
	}

	return off
}

// lineTail returns the offset where the line holding off ends (its terminator or the end of
// src) when only spaces, tabs and comments closed on that line follow off; otherwise the
// offset of the first byte that is something else.
func lineTail(src []byte, off int) int {
	for off < len(src) {
		switch {
		case src[off] == ' ' || src[off] == '\t':
			off++
		case src[off] == '\n' || (src[off] == '\r' && off+1 < len(src) && src[off+1] == '\n'):
			return off
		case bytes.HasPrefix(src[off:], []byte("//")):
			return lineEnd(src, off)
		case bytes.HasPrefix(src[off:], []byte("/*")):
			end := bytes.Index(src[off+2:], []byte("*/"))
			if end < 0 || bytes.IndexByte(src[off:off+2+end], '\n') >= 0 {
				return off
			}

			off += end + 4
		default:
			return off
		}
	}

	return off
}

// atLineEnd reports whether off is a line terminator or the end of src.
func atLineEnd(src []byte, off int) bool {
	return off == len(src) || src[off] == '\n' || src[off] == '\r'
}

// render appends v as JSON: pretty-printed at indentation ind, or compact on one line.
func (d *jsonDoc) render(dst []byte, v hujson.Value, ind string, pretty bool) []byte {
	var (
		n          int
		open, shut byte
		elem       func(dst []byte, i int, ind string) []byte
	)

	switch t := v.Value.(type) {
	case *hujson.Object:
		n, open, shut = len(t.Members), '{', '}'
		elem = func(dst []byte, i int, ind string) []byte {
			dst = append(dst, literalOf(t.Members[i].Name)...)
			dst = append(dst, ':', ' ')

			return d.render(dst, t.Members[i].Value, ind, pretty)
		}
	case *hujson.Array:
		n, open, shut = len(t.Elements), '[', ']'
		elem = func(dst []byte, i int, ind string) []byte {
			return d.render(dst, t.Elements[i], ind, pretty)
		}
	default:
		return append(dst, literalOf(v)...)
	}

	dst = append(dst, open)
	inner := ind + d.unit

	for i := range n {
		switch {
		case pretty:
			if i > 0 {
				dst = append(dst, ',')
			}

			dst = append(dst, d.nl...)
			dst = append(dst, inner...)
		case i > 0:
			dst = append(dst, ',', ' ')
		}

		dst = elem(dst, i, inner)
	}

	if pretty && n > 0 {
		dst = append(dst, d.nl...)
		dst = append(dst, ind...)
	}

	return append(dst, shut)
}

// member renders `"key": value` at indentation ind.
func (d *jsonDoc) member(key string, v hujson.Value, ind string, pretty bool) []byte {
	dst := quote(nil, key, false)
	dst = append(dst, ':', ' ')

	return d.render(dst, v, ind, pretty)
}

// multiline reports whether the closing brace of obj starts its own line.
func (d *jsonDoc) multiline(obj jsonObject) bool {
	return firstOnLine(d.src, obj.val.EndOffset-1)
}

// replace swaps the value of member idx of obj for v.
func (d *jsonDoc) replace(obj jsonObject, idx int, v hujson.Value) []splice {
	m := &obj.obj.Members[idx]
	text := d.render(nil, v, string(indentOf(d.src, m.Name.StartOffset)), d.multiline(obj))

	return []splice{{start: m.Value.StartOffset, end: m.Value.EndOffset, text: text}}
}

// insert adds the member key: v at the end of obj.
func (d *jsonDoc) insert(obj jsonObject, key string, v hujson.Value) ([]splice, error) {
	o := obj.obj
	open, shut := obj.val.StartOffset, obj.val.EndOffset-1
	outer := string(indentOf(d.src, open))

	if len(o.Members) == 0 {
		switch {
		case isBlank(d.src[open+1:shut]) && obj.inline:
			text := append([]byte{'{'}, d.member(key, v, "", false)...)

			return []splice{{start: open, end: shut + 1, text: append(text, '}')}}, nil
		case isBlank(d.src[open+1 : shut]):
			inner := outer + d.unit
			text := append([]byte{'{'}, d.nl...)
			text = append(text, inner...)
			text = append(text, d.member(key, v, inner, true)...)
			text = append(text, d.nl...)
			text = append(text, outer...)

			return []splice{{start: open, end: shut + 1, text: append(text, '}')}}, nil
		}

		if !firstOnLine(d.src, shut) {
			return nil, fmt.Errorf("%w: a one-line object holding only comments", ErrLayout)
		}

		at := lineEnd(d.src, lineStart(d.src, shut)-1)
		text := append([]byte(d.nl), outer+d.unit...)

		return []splice{{start: at, end: at, text: append(text, d.member(key, v, outer+d.unit, true)...)}}, nil
	}

	last := &o.Members[len(o.Members)-1]
	end := last.Value.EndOffset
	comma := skipTrivia(d.src, end)
	hasComma := d.src[comma] == ','

	if !d.multiline(obj) {
		if hasComma {
			text := append([]byte{' '}, d.member(key, v, "", false)...)

			return []splice{{start: comma + 1, end: comma + 1, text: append(text, ',')}}, nil
		}

		return []splice{{start: end, end: end, text: append([]byte(", "), d.member(key, v, "", false)...)}}, nil
	}

	inner := outer + d.unit
	if firstOnLine(d.src, last.Name.StartOffset) {
		inner = string(indentOf(d.src, last.Name.StartOffset))
	}

	after := end
	if hasComma {
		after = comma + 1
	}

	at := lineTail(d.src, after)
	if !atLineEnd(d.src, at) {
		return nil, fmt.Errorf("%w: a comment spanning lines follows the last member", ErrLayout)
	}

	text := append([]byte(d.nl), inner...)
	text = append(text, d.member(key, v, inner, true)...)

	if hasComma {
		return []splice{{start: at, end: at, text: append(text, ',')}}, nil
	}

	return []splice{{start: end, end: end, text: []byte{','}}, {start: at, end: at, text: text}}, nil
}

// remove deletes member idx of obj: its whole line when it has the line to itself,
// otherwise just the member and one separating comma.
func (d *jsonDoc) remove(obj jsonObject, idx int) ([]splice, error) {
	o := obj.obj
	open, shut := obj.val.StartOffset, obj.val.EndOffset-1
	n := len(o.Members)
	m := &o.Members[idx]
	nameAt, valEnd := m.Name.StartOffset, m.Value.EndOffset
	comma := skipTrivia(d.src, valEnd)
	hasComma := d.src[comma] == ','

	memEnd := valEnd
	if hasComma {
		memEnd = comma + 1
	}

	prevComma := func() int {
		return skipTrivia(d.src, o.Members[idx-1].Value.EndOffset)
	}

	if tail := lineTail(d.src, memEnd); firstOnLine(d.src, nameAt) && atLineEnd(d.src, tail) {
		start, end := lineStart(d.src, nameAt), nextLine(d.src, tail)

		switch {
		case n == 1 && isBlank(d.src[open+1:start]) && isBlank(d.src[end:shut]):
			return []splice{{start: open, end: shut + 1, text: []byte("{}")}}, nil
		case idx == n-1 && idx > 0 && !hasComma:
			pc := prevComma()

			return []splice{{start: pc, end: pc + 1}, {start: start, end: end}}, nil
		default:
			return []splice{{start: start, end: end}}, nil
		}
	}

	switch {
	case n == 1:
		if isBlank(d.src[open+1:nameAt]) && isBlank(d.src[memEnd:shut]) {
			return []splice{{start: open, end: shut + 1, text: []byte("{}")}}, nil
		}

		return []splice{{start: nameAt, end: memEnd}}, nil
	case idx < n-1:
		// The member, its comma and the spaces after it; a comment before the
		// next member belongs to that member.
		end := memEnd
		for end < shut && (d.src[end] == ' ' || d.src[end] == '\t') {
			end++
		}

		return []splice{{start: nameAt, end: end}}, nil
	case hasComma:
		return []splice{{start: prevComma() + 1, end: memEnd}}, nil
	default:
		// From the comma before the member: a comment between the previous
		// value and that comma stays with the previous member.
		return []splice{{start: prevComma(), end: valEnd}}, nil
	}
}
