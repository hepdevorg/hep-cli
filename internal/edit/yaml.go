package edit

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/tailscale/hujson"
	"gopkg.in/yaml.v3"
)

const yamlFormat = "YAML document"

// yamlDoc is a parsed YAML document with the line layout of its source.
type yamlDoc struct {
	src   []byte
	nl    string
	lines []int      // offset of the first byte of each line
	root  *yaml.Node // nil when the document is empty
}

func parseYAML(src []byte) (*yamlDoc, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))

	var doc, next yaml.Node
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("edit: parse YAML: %w", err)
	}

	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("edit: parse YAML: %w", err)
		}

		return nil, fmt.Errorf("%w: the file holds several YAML documents", ErrLayout)
	}

	d := &yamlDoc{src: src, nl: newline(src), lines: []int{0}}
	for i, c := range src {
		if c == '\n' && i+1 < len(src) {
			d.lines = append(d.lines, i+1)
		}
	}

	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		root := doc.Content[0]
		if root.Kind != yaml.ScalarNode || root.Tag != "!!null" || root.Value != "" {
			d.root = root
		}
	}

	return d, nil
}

// editable reports ErrLayout unless the document is empty or a block mapping without an
// explicit document end.
func (d *yamlDoc) editable() error {
	if d.root != nil && (d.root.Kind != yaml.MappingNode || d.root.Style&yaml.FlowStyle != 0) {
		return fmt.Errorf("%w: the document is not a block mapping", ErrLayout)
	}

	for n := 1; n <= len(d.lines); n++ {
		if t := d.line(n); bytes.HasPrefix(t, []byte("...")) && (len(t) == 3 || t[3] == ' ' || t[3] == '\t') {
			return fmt.Errorf("%w: the document has an explicit end marker", ErrLayout)
		}
	}

	return nil
}

// line returns line n (1-based) without its terminator.
func (d *yamlDoc) line(n int) []byte {
	off := d.lines[n-1]

	return d.src[off:lineEnd(d.src, off)]
}

// isContent reports whether line n belongs to a mapping entry whose key sits at column col
// (0-based): a line that is neither blank nor a comment, or a comment indented past col.
func (d *yamlDoc) isContent(n, col int) bool {
	t := d.line(n)
	body := bytes.TrimLeft(t, " \t")

	switch {
	case len(bytes.TrimSpace(body)) == 0:
		return false
	case body[0] == '#':
		return len(t)-len(body) > col
	default:
		return true
	}
}

// spanEnd returns the last line of the entry whose key is on line start at column col and
// whose next sibling (or the end of its parent) is on line limit.
func (d *yamlDoc) spanEnd(start, limit, col int) int {
	for n := limit - 1; n > start; n-- {
		if d.isContent(n, col) {
			return n
		}
	}

	return start
}

// keyCol returns the column (0-based) of a block mapping key, which must start its line.
func (d *yamlDoc) keyCol(k *yaml.Node) (int, error) {
	t := d.line(k.Line)
	col := len(t) - len(bytes.TrimLeft(t, " "))

	if col != k.Column-1 {
		return 0, fmt.Errorf("%w: the key %q does not start its line", ErrLayout, k.Value)
	}

	return col, nil
}

// limit returns the line of the key after entry i of mapping m, or outer for the last entry.
func limit(m *yaml.Node, i, outer int) int {
	if 2*i+2 < len(m.Content) {
		return m.Content[2*i+2].Line
	}

	return outer
}

// findKey returns the index of the entry named key in mapping m, or -1.
func findKey(m *yaml.Node, key string) int {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key {
			return i / 2
		}
	}

	return -1
}

// unit returns the indentation one nesting level adds, from the first nested block mapping;
// two spaces when there is none.
func (d *yamlDoc) unit() int {
	var walk func(m *yaml.Node) int

	walk = func(m *yaml.Node) int {
		for i := 0; i+1 < len(m.Content); i += 2 {
			k, v := m.Content[i], m.Content[i+1]
			if v.Kind != yaml.MappingNode || v.Style&yaml.FlowStyle != 0 || len(v.Content) == 0 {
				continue
			}

			if diff := v.Content[0].Column - k.Column; diff > 0 {
				return diff
			}

			if u := walk(v); u > 0 {
				return u
			}
		}

		return 0
	}

	if d.root != nil {
		if u := walk(d.root); u > 0 {
			return u
		}
	}

	return 2
}

func yamlSemantic(src []byte) (map[string]any, error) {
	var v any
	if err := yaml.Unmarshal(src, &v); err != nil {
		return nil, fmt.Errorf("edit: parse YAML: %w", err)
	}

	g, err := fromDecoded(v)
	if err != nil {
		return nil, err
	}

	switch t := g.(type) {
	case nil:
		return map[string]any{}, nil
	case map[string]any:
		return t, nil
	default:
		return nil, fmt.Errorf("%w: the document is not a mapping", ErrLayout)
	}
}

func verifyYAML(before map[string]any, out []byte, top, key string, want any, set bool) error {
	after, err := yamlSemantic(out)
	if err != nil {
		return errBroken(yamlFormat, err)
	}

	return verify(yamlFormat, before, after, []string{top, key}, want, set)
}

// YAMLGet returns the value of the entry key of the top-level mapping top, in canonical form.
func YAMLGet(src []byte, top, key string) (canonicalValue []byte, found bool, err error) {
	doc, err := yamlSemantic(src)
	if err != nil {
		return nil, false, err
	}

	v, ok := lookup(doc, []string{top, key})
	if !ok {
		return nil, false, nil
	}

	return canonical(v), true, nil
}

// YAMLSet sets the entry key of the top-level block mapping top to value (standard JSON),
// rendered as block YAML indented like its siblings. A new entry goes after the last entry of
// top; a missing top goes at the end of the file; an existing entry is replaced in place. A
// flow mapping on the way is ErrLayout.
func YAMLSet(src []byte, top, key string, value []byte) ([]byte, error) {
	val, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	d, err := parseYAML(src)
	if err != nil {
		return nil, err
	}

	if err := d.editable(); err != nil {
		return nil, err
	}

	before, err := yamlSemantic(src)
	if err != nil {
		return nil, err
	}

	want := fromHuJSON(val)
	if cur, ok := lookup(before, []string{top, key}); ok && string(canonical(cur)) == string(canonical(want)) {
		return src, nil
	}

	sp, err := d.setSplice(top, key, val)
	if err != nil {
		return nil, err
	}

	out, err := apply(src, []splice{sp})
	if err != nil {
		return nil, err
	}

	if err := verifyYAML(before, out, top, key, want, true); err != nil {
		return nil, err
	}

	return out, nil
}

func (d *yamlDoc) setSplice(top, key string, val hujson.Value) (splice, error) {
	w := yamlWriter{nl: d.nl, unit: d.unit()}

	ti := -1
	if d.root != nil {
		ti = findKey(d.root, top)
	}

	if ti < 0 {
		col := 0

		if d.root != nil && len(d.root.Content) > 0 {
			var err error
			if col, err = d.keyCol(d.root.Content[0]); err != nil {
				return splice{}, err
			}
		}

		text := yamlKey(appendSpaces(nil, col), top)
		text = append(append(text, ':'), d.nl...)
		text = w.entry(text, key, val, col+w.unit)

		if len(d.src) > 0 && !endsWithNewline(d.src) {
			text = append([]byte(d.nl), text...)
		} else {
			text = append(text, d.nl...)
		}

		return splice{start: len(d.src), end: len(d.src), text: text}, nil
	}

	tk, tv := d.root.Content[2*ti], d.root.Content[2*ti+1]

	topCol, err := d.keyCol(tk)
	if err != nil {
		return splice{}, err
	}

	topLimit := limit(d.root, ti, len(d.lines)+1)
	entryCol := topCol + w.unit

	switch {
	case tv.Kind == yaml.MappingNode && tv.Style&yaml.FlowStyle == 0:
		if ei := findKey(tv, key); ei >= 0 {
			ek := tv.Content[2*ei]

			col, err := d.keyCol(ek)
			if err != nil {
				return splice{}, err
			}

			end := d.spanEnd(ek.Line, limit(tv, ei, topLimit), col)

			return splice{
				start: d.lines[ek.Line-1],
				end:   lineEnd(d.src, d.lines[end-1]),
				text:  w.entry(nil, key, val, col),
			}, nil
		}

		if entryCol, err = d.keyCol(tv.Content[0]); err != nil {
			return splice{}, err
		}
	case tv.Kind == yaml.ScalarNode && tv.Tag == "!!null" && tv.Value == "":
	default:
		return splice{}, fmt.Errorf("%w: %q is not a block mapping", ErrLayout, top)
	}

	at := lineEnd(d.src, d.lines[d.spanEnd(tk.Line, topLimit, topCol)-1])

	return splice{start: at, end: at, text: w.entry([]byte(d.nl), key, val, entryCol)}, nil
}

// YAMLDelete removes the entry key of the top-level block mapping top. When that leaves top
// empty and top's line is a bare `top:` (no comment, anchor or tag), top goes too, so
// YAMLDelete undoes a YAMLSet that created it. An absent entry leaves src unchanged.
func YAMLDelete(src []byte, top, key string) ([]byte, error) {
	d, err := parseYAML(src)
	if err != nil {
		return nil, err
	}

	if err := d.editable(); err != nil {
		return nil, err
	}

	if d.root == nil {
		return src, nil
	}

	ti := findKey(d.root, top)
	if ti < 0 {
		return src, nil
	}

	tk, tv := d.root.Content[2*ti], d.root.Content[2*ti+1]
	if tv.Kind != yaml.MappingNode {
		return src, nil
	}

	ei := findKey(tv, key)

	switch {
	case ei < 0:
		return src, nil
	case tv.Style&yaml.FlowStyle != 0:
		return nil, fmt.Errorf("%w: %q is a flow mapping", ErrLayout, top)
	}

	from, to, err := d.deleteSpan(tk, tv, ti, ei)
	if err != nil {
		return nil, err
	}

	before, err := yamlSemantic(src)
	if err != nil {
		return nil, err
	}

	out, err := apply(src, []splice{{start: from, end: to}})
	if err != nil {
		return nil, err
	}

	if err := verifyYAML(before, out, top, key, nil, false); err != nil {
		return nil, err
	}

	return out, nil
}

// deleteSpan returns the bytes to remove for entry ei of top (key tk, mapping tv, entry ti
// of the root): the entry's lines, or all of top's when the entry is its only content.
func (d *yamlDoc) deleteSpan(tk, tv *yaml.Node, ti, ei int) (from, to int, err error) {
	ek := tv.Content[2*ei]

	topCol, err := d.keyCol(tk)
	if err != nil {
		return 0, 0, err
	}

	col, err := d.keyCol(ek)
	if err != nil {
		return 0, 0, err
	}

	topLimit := limit(d.root, ti, len(d.lines)+1)
	start, end := ek.Line, d.spanEnd(ek.Line, limit(tv, ei, topLimit), col)

	if len(tv.Content) == 2 && d.bareKey(tk.Line) && d.spanEnd(tk.Line, topLimit, topCol) == end &&
		d.blank(tk.Line+1, ek.Line) {
		start = tk.Line
	}

	from, to = removeLines(d.src, d.lines[start-1], nextLine(d.src, d.lines[end-1]), false)

	return from, to, nil
}

// bareKey reports whether line n is just `key:`, with no comment, anchor or tag.
func (d *yamlDoc) bareKey(n int) bool {
	t := bytes.TrimRight(d.line(n), " \t")

	return bytes.IndexByte(t, '#') < 0 && bytes.HasSuffix(t, []byte(":"))
}

// blank reports whether lines [from, to) are all blank.
func (d *yamlDoc) blank(from, to int) bool {
	for n := from; n < to; n++ {
		if !isBlank(d.line(n)) {
			return false
		}
	}

	return true
}

// yamlWriter renders JSON values as block YAML.
type yamlWriter struct {
	nl   string
	unit int
}

// entry appends `key: value` with the key at column col.
func (w yamlWriter) entry(dst []byte, key string, v hujson.Value, col int) []byte {
	dst = yamlKey(appendSpaces(dst, col), key)
	dst = append(dst, ':')

	switch t := v.Value.(type) {
	case *hujson.Object:
		if len(t.Members) == 0 {
			return append(dst, " {}"...)
		}

		return w.mapping(append(dst, w.nl...), t, col+w.unit)
	case *hujson.Array:
		if len(t.Elements) == 0 {
			return append(dst, " []"...)
		}

		return w.sequence(append(dst, w.nl...), t, col+w.unit)
	default:
		return yamlScalar(append(dst, ' '), literalOf(v))
	}
}

func (w yamlWriter) mapping(dst []byte, o *hujson.Object, col int) []byte {
	for i := range o.Members {
		if i > 0 {
			dst = append(dst, w.nl...)
		}

		dst = w.entry(dst, memberName(&o.Members[i]), o.Members[i].Value, col)
	}

	return dst
}

// sequence appends one `- item` line per element, the dashes at column col. Non-empty
// objects and arrays start on the dash's line and continue two columns in.
func (w yamlWriter) sequence(dst []byte, a *hujson.Array, col int) []byte {
	for i, e := range a.Elements {
		if i > 0 {
			dst = append(dst, w.nl...)
		}

		start := len(dst)

		switch t := e.Value.(type) {
		case *hujson.Object:
			if len(t.Members) > 0 {
				dst = w.mapping(dst, t, col+2)
				dst[start+col] = '-'

				continue
			}

			dst = append(appendSpaces(dst, col), "- {}"...)
		case *hujson.Array:
			if len(t.Elements) > 0 {
				dst = w.sequence(dst, t, col+2)
				dst[start+col] = '-'

				continue
			}

			dst = append(appendSpaces(dst, col), "- []"...)
		default:
			dst = yamlScalar(append(appendSpaces(dst, col), '-', ' '), literalOf(e))
		}
	}

	return dst
}

func appendSpaces(dst []byte, n int) []byte {
	for range n {
		dst = append(dst, ' ')
	}

	return dst
}

func yamlScalar(dst []byte, lit hujson.Literal) []byte {
	if lit.Kind() == '"' {
		return yamlString(dst, lit.String(), false)
	}

	return append(dst, lit...)
}

func yamlKey(dst []byte, s string) []byte {
	return yamlString(dst, s, true)
}

// yamlString appends s plain when no YAML reader could take it for anything but that
// string, otherwise double-quoted.
func yamlString(dst []byte, s string, key bool) []byte {
	if yamlPlain(s, key) {
		return append(dst, s...)
	}

	return quote(dst, s, true)
}

// yamlReserved holds the plain scalars YAML 1.1 or 1.2 readers resolve to booleans or null.
var yamlReserved = map[string]bool{
	"y": true, "n": true, "yes": true, "no": true, "on": true, "off": true,
	"true": true, "false": true, "null": true, "~": true,
}

// yamlPlain reports whether s can be written as a plain scalar: it starts with a letter, '_'
// or '/', holds only letters, digits and "_/-.+@" (and, outside keys, ':' not at the end),
// and is not a reserved word. Numbers, dates and anything with spaces or indicators are
// quoted.
func yamlPlain(s string, key bool) bool {
	if s == "" || yamlReserved[strings.ToLower(s)] {
		return false
	}

	for i, r := range s {
		switch {
		case r == '_' || r == '/' || unicode.IsLetter(r):
		case i == 0:
			return false
		case unicode.IsDigit(r) || strings.ContainsRune("-.+@", r):
		case r == ':' && !key && i < len(s)-1:
		default:
			return false
		}
	}

	return true
}
