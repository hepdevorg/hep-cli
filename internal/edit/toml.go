package edit

import (
	"errors"
	"fmt"
	"slices"

	"github.com/bytedance/sonic"
	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
	"github.com/tailscale/hujson"
)

const tomlFormat = "TOML document"

// InlineTables lists keys whose object values TOMLSetTable renders as TOML inline tables
// (`http_headers = { "X-Harness-ID" = "..." }`) instead of sub-tables.
var InlineTables = map[string]bool{"http_headers": true, "env_http_headers": true}

var errTOMLNull = errors.New("edit: TOML has no null")

// tomlExpr is one key-value or table header of a TOML document.
type tomlExpr struct {
	kind  unstable.Kind // unstable.KeyValue, unstable.Table or unstable.ArrayTable
	key   []string
	start int // offset of the first byte of the expression's line
	end   int // offset just past the expression (its value, or its header's closing brackets)
	value int // key-values: offset of the value
}

// tomlBlock is a table header with the key-values under it.
type tomlBlock struct {
	header tomlExpr
	kvs    []tomlExpr
	end    int // offset just past the line terminator of the block's last expression
}

// tomlDoc is a TOML document's top-level key-values and table blocks, in order.
type tomlDoc struct {
	src    []byte
	nl     string
	top    []tomlExpr
	blocks []tomlBlock
}

func parseTOML(src []byte) (*tomlDoc, error) {
	d := &tomlDoc{src: src, nl: newline(src)}

	var p unstable.Parser

	p.Reset(src)

	for p.NextExpression() {
		e := p.Expression()
		if e.Kind != unstable.KeyValue && e.Kind != unstable.Table && e.Kind != unstable.ArrayTable {
			continue
		}

		x := tomlExpr{kind: e.Kind, start: -1}
		keyEnd := 0

		for it := e.Key(); it.Next(); {
			k := it.Node()
			x.key = append(x.key, string(k.Data))

			if x.start < 0 {
				x.start = lineStart(src, int(k.Raw.Offset))
			}

			keyEnd = int(k.Raw.Offset + k.Raw.Length)
		}

		switch e.Kind {
		case unstable.KeyValue:
			x.end = int(e.Raw.Offset + e.Raw.Length)
			x.value = skipSpaces(src, skipSpaces(src, keyEnd)+1)

			if len(d.blocks) == 0 {
				d.top = append(d.top, x)
			} else {
				b := &d.blocks[len(d.blocks)-1]
				b.kvs = append(b.kvs, x)
				b.end = nextLine(src, x.end)
			}
		case unstable.ArrayTable:
			x.end = skipSpaces(src, keyEnd) + 2
			d.blocks = append(d.blocks, tomlBlock{header: x, end: nextLine(src, x.end)})
		default:
			x.end = skipSpaces(src, keyEnd) + 1
			d.blocks = append(d.blocks, tomlBlock{header: x, end: nextLine(src, x.end)})
		}
	}

	if err := p.Error(); err != nil {
		return nil, fmt.Errorf("edit: parse TOML: %w", err)
	}

	return d, nil
}

func skipSpaces(src []byte, off int) int {
	for off < len(src) && (src[off] == ' ' || src[off] == '\t') {
		off++
	}

	return off
}

func hasPrefix(key, prefix []string) bool {
	return len(key) >= len(prefix) && slices.Equal(key[:len(prefix)], prefix)
}

// tableBlocks returns the blocks of table name and of every sub-table under it. Any other
// definition of name (dotted keys, an inline table, an array of tables, or a key-value
// defining a table name sits in) is ErrLayout.
func (d *tomlDoc) tableBlocks(name []string) ([]tomlBlock, error) {
	var blocks []tomlBlock

	other := func(full []string) error {
		if hasPrefix(full, name) || hasPrefix(name, full) {
			return fmt.Errorf("%w: a key-value defines part of the table", ErrLayout)
		}

		return nil
	}

	for _, kv := range d.top {
		if err := other(kv.key); err != nil {
			return nil, err
		}
	}

	for _, b := range d.blocks {
		h := b.header.key

		switch {
		case hasPrefix(h, name) && (b.header.kind == unstable.Table || len(h) > len(name)):
			blocks = append(blocks, b)

			continue
		case b.header.kind == unstable.ArrayTable && hasPrefix(name, h):
			return nil, fmt.Errorf("%w: the table is defined as an array of tables", ErrLayout)
		}

		for _, kv := range b.kvs {
			if err := other(append(h[:len(h):len(h)], kv.key...)); err != nil {
				return nil, err
			}
		}
	}

	return blocks, nil
}

// topKey returns the index in d.top of the top-level key-value key, or -1. A dotted key or a
// table header defining key is ErrLayout.
func (d *tomlDoc) topKey(key string) (int, error) {
	idx := -1

	for i, kv := range d.top {
		if kv.key[0] != key {
			continue
		}

		if len(kv.key) > 1 {
			return -1, fmt.Errorf("%w: %q is defined with dotted keys", ErrLayout, key)
		}

		idx = i
	}

	for _, b := range d.blocks {
		if b.header.key[0] == key {
			return -1, fmt.Errorf("%w: %q is a table", ErrLayout, key)
		}
	}

	return idx, nil
}

func tomlSemantic(src []byte) (map[string]any, error) {
	var m map[string]any
	if err := toml.Unmarshal(src, &m); err != nil {
		return nil, fmt.Errorf("edit: parse TOML: %w", err)
	}

	g, err := fromDecoded(m)
	if err != nil {
		return nil, err
	}

	if t, ok := g.(map[string]any); ok {
		return t, nil
	}

	return map[string]any{}, nil
}

func verifyTOML(before map[string]any, out []byte, path []string, want any, set bool) error {
	after, err := tomlSemantic(out)
	if err != nil {
		return errBroken(tomlFormat, err)
	}

	return verify(tomlFormat, before, after, path, want, set)
}

func tomlGet(src []byte, path []string) ([]byte, bool, error) {
	doc, err := tomlSemantic(src)
	if err != nil {
		return nil, false, err
	}

	v, ok := lookup(doc, path)
	if !ok {
		return nil, false, nil
	}

	return canonical(v), true, nil
}

// TOMLGetTable returns table name (key parts, e.g. "model_providers", "hep-qa") with all its
// sub-tables, in canonical form.
func TOMLGetTable(src []byte, name ...string) (canonicalValue []byte, found bool, err error) {
	if len(name) == 0 {
		return nil, false, errEmptyPath
	}

	return tomlGet(src, name)
}

// TOMLSetTable sets table name to value, a standard JSON object. Nested objects become
// sub-tables, except under keys listed in InlineTables, which render inline; arrays and
// their elements render inline. An existing table is replaced: its block (from its header
// line through its last key-value) and the blocks of every name.* sub-table, wherever they
// are, are removed and the new rendering goes where the first of them was. A new table is
// appended at the end of the file after one blank line. A table defined any other way
// (dotted keys, inline table, array of tables) is ErrLayout.
func TOMLSetTable(src, value []byte, name ...string) ([]byte, error) {
	if len(name) == 0 {
		return nil, errEmptyPath
	}

	val, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	obj, ok := val.Value.(*hujson.Object)
	if !ok {
		return nil, errors.New("edit: a TOML table value must be a JSON object")
	}

	d, err := parseTOML(src)
	if err != nil {
		return nil, err
	}

	blocks, err := d.tableBlocks(name)
	if err != nil {
		return nil, err
	}

	before, err := tomlSemantic(src)
	if err != nil {
		return nil, err
	}

	want := fromHuJSON(val)
	if cur, ok := lookup(before, name); ok && string(canonical(cur)) == string(canonical(want)) {
		return src, nil
	}

	text, err := d.table(nil, name, obj)
	if err != nil {
		return nil, err
	}

	var splices []splice

	switch {
	case len(blocks) > 0:
		first := blocks[0]
		if first.end == len(src) && !endsWithNewline(src) {
			text = text[:len(text)-len(d.nl)]
		}

		splices = append(splices, splice{start: first.header.start, end: first.end, text: text})

		for _, b := range blocks[1:] {
			from, to := removeLines(src, b.header.start, b.end, true)
			splices = append(splices, splice{start: from, end: to})
		}
	case len(src) == 0:
		splices = append(splices, splice{text: text})
	default:
		sep := []byte(d.nl)
		if !endsWithNewline(src) {
			sep = append(sep, d.nl...)
			text = text[:len(text)-len(d.nl)]
		}

		splices = append(splices, splice{start: len(src), end: len(src), text: append(sep, text...)})
	}

	out, err := apply(src, splices)
	if err != nil {
		return nil, err
	}

	if err := verifyTOML(before, out, name, want, true); err != nil {
		return nil, err
	}

	return out, nil
}

// TOMLDeleteTable removes table name and every name.* sub-table, each with the blank line
// that separated it when nothing but a blank line or the end of the file follows. An absent
// table leaves src unchanged.
func TOMLDeleteTable(src []byte, name ...string) ([]byte, error) {
	if len(name) == 0 {
		return nil, errEmptyPath
	}

	d, err := parseTOML(src)
	if err != nil {
		return nil, err
	}

	blocks, err := d.tableBlocks(name)
	if err != nil {
		return nil, err
	}

	if len(blocks) == 0 {
		return src, nil
	}

	splices := make([]splice, 0, len(blocks))

	for _, b := range blocks {
		from, to := removeLines(src, b.header.start, b.end, true)
		splices = append(splices, splice{start: from, end: to})
	}

	return d.finish(splices, name, nil, false)
}

// TOMLGetKey returns the top-level key key, in canonical form.
func TOMLGetKey(src []byte, key string) (canonicalValue []byte, found bool, err error) {
	return tomlGet(src, []string{key})
}

// TOMLSetKey sets the top-level key key to value, a JSON scalar or array (an object renders
// as an inline table). An existing value is replaced in place; a new key goes on the line
// after the last top-level key-value, or at the top of the file when there is none. A key
// defined by a table header or dotted keys is ErrLayout.
func TOMLSetKey(src []byte, key string, value []byte) ([]byte, error) {
	val, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	d, err := parseTOML(src)
	if err != nil {
		return nil, err
	}

	idx, err := d.topKey(key)
	if err != nil {
		return nil, err
	}

	before, err := tomlSemantic(src)
	if err != nil {
		return nil, err
	}

	want := fromHuJSON(val)
	if cur, ok := lookup(before, []string{key}); ok && string(canonical(cur)) == string(canonical(want)) {
		return src, nil
	}

	rendered, err := tomlValue(nil, val)
	if err != nil {
		return nil, err
	}

	var sp splice

	switch {
	case idx >= 0:
		sp = splice{start: d.top[idx].value, end: d.top[idx].end, text: rendered}
	case len(d.top) > 0:
		at := lineEnd(src, d.top[len(d.top)-1].end)
		text := tomlKey([]byte(d.nl), key)
		sp = splice{start: at, end: at, text: append(append(text, " = "...), rendered...)}
	default:
		text := append(append(tomlKey(nil, key), " = "...), rendered...)
		sp = splice{text: append(text, d.nl...)}
	}

	out, err := apply(src, []splice{sp})
	if err != nil {
		return nil, err
	}

	if err := verifyTOML(before, out, []string{key}, want, true); err != nil {
		return nil, err
	}

	return out, nil
}

// TOMLDeleteKey removes the line(s) of the top-level key key. An absent key leaves src
// unchanged.
func TOMLDeleteKey(src []byte, key string) ([]byte, error) {
	d, err := parseTOML(src)
	if err != nil {
		return nil, err
	}

	idx, err := d.topKey(key)
	if err != nil {
		return nil, err
	}

	if idx < 0 {
		return src, nil
	}

	kv := d.top[idx]
	from, to := removeLines(src, kv.start, nextLine(src, kv.end), false)

	return d.finish([]splice{{start: from, end: to}}, []string{key}, nil, false)
}

// TOMLDeleteTableKey removes the line(s) of key in table name, and the table when nothing else
// is in it. An absent key leaves src unchanged. One defined any other way than below the
// table's own header is ErrLayout.
func TOMLDeleteTableKey(src []byte, key string, name ...string) ([]byte, error) {
	path := slices.Concat(name, []string{key})

	if _, found, err := tomlGet(src, path); err != nil || !found {
		return src, err
	}

	d, err := parseTOML(src)
	if err != nil {
		return nil, err
	}

	for _, b := range d.blocks {
		if b.header.kind != unstable.Table || !slices.Equal(b.header.key, name) {
			continue
		}

		for _, kv := range b.kvs {
			if !slices.Equal(kv.key, []string{key}) {
				continue
			}

			from, to := removeLines(src, kv.start, nextLine(src, kv.end), false)

			out, err := d.finish([]splice{{start: from, end: to}}, path, nil, false)
			if err != nil {
				return nil, err
			}

			if left, _, err := tomlGet(out, name); err != nil || string(left) != "{}" {
				return out, err
			}

			return TOMLDeleteTable(out, name...)
		}
	}

	return nil, fmt.Errorf("%w: %q is not below its table's header", ErrLayout, key)
}

// TOMLStringAdd adds text after the strings that the array key of table name holds, on the
// line of the last one, and creates what is missing of them. One it already holds leaves src
// unchanged. Any other definition of the array is ErrLayout.
func TOMLStringAdd(src []byte, text, key string, name ...string) ([]byte, error) {
	list, err := tomlStrings(src, key, name)
	if err != nil || slices.Contains(list.values, text) {
		return src, err
	}

	want := make([]any, 0, len(list.values)+1)
	for _, value := range list.values {
		want = append(want, value)
	}

	var (
		at     splice
		quoted = quote(nil, text, true)
	)

	switch {
	case !list.table:
		return TOMLSetTable(
			src,
			slices.Concat([]byte(`{`), quote(nil, key, true), []byte(`:[`), quoted, []byte(`]}`)),
			name...)
	case !list.found:
		line := append(tomlKey([]byte(list.doc.nl), key), " = ["...)
		at = splice{start: list.after, end: list.after, text: append(append(line, quoted...), ']')}
	case len(list.spans) == 0:
		at = splice{start: list.after, end: list.after, text: quoted}
	default:
		end := list.spans[len(list.spans)-1].end
		at = splice{start: end, end: end, text: append([]byte(", "), quoted...)}
	}

	return list.doc.finish([]splice{at}, slices.Concat(name, []string{key}), append(want, text), true)
}

// TOMLStringRemove removes text from the array key of table name, so it undoes a
// TOMLStringAdd: the array goes with its last string, and the table with its last key. One it
// does not hold leaves src unchanged. An array not written as TOMLStringAdd takes it is
// ErrLayout.
func TOMLStringRemove(src []byte, text, key string, name ...string) ([]byte, error) {
	list, err := tomlStrings(src, key, name)
	if err != nil {
		return nil, err
	}

	i := slices.Index(list.values, text)

	switch {
	case i < 0:
		return src, nil
	case len(list.values) == 1:
		return TOMLDeleteTableKey(src, key, name...)
	}

	want := make([]any, 0, len(list.values)-1)

	for j, value := range list.values {
		if j != i {
			want = append(want, value)
		}
	}

	// The comma beside it goes along, but no comment.
	cut := splice{start: list.spans[i].start}

	switch {
	case i > 0 && !slices.Contains(src[list.spans[i-1].end:cut.start], '#'):
		cut.start, cut.end = list.spans[i-1].end, list.spans[i].end
	case i+1 < len(list.spans) && !slices.Contains(src[list.spans[i].end:list.spans[i+1].start], '#'):
		cut.end = list.spans[i+1].start
	default:
		return nil, fmt.Errorf("%w: comments surround %q", ErrLayout, text)
	}

	return list.doc.finish([]splice{cut}, slices.Concat(name, []string{key}), want, true)
}

// tomlList is an array of strings in a table: its strings, and where each is. after is where
// to add the first one, or without the array the line for it.
type tomlList struct {
	doc          *tomlDoc
	values       []string
	spans        []struct{ start, end int }
	after        int
	table, found bool
}

func tomlStrings(src []byte, key string, name []string) (tomlList, error) {
	d, err := parseTOML(src)
	if err != nil {
		return tomlList{}, err
	}

	list := tomlList{doc: d}

	if _, list.table, err = tomlGet(src, name); err != nil || !list.table {
		return list, err
	}

	raw, found, err := tomlGet(src, slices.Concat(name, []string{key}))
	if err != nil {
		return list, err
	}

	list.found = found
	elsewhere := fmt.Errorf("%w: %q is not a plain array below its table's header", ErrLayout, key)

	if found && sonic.Unmarshal(raw, &list.values) != nil {
		return list, elsewhere
	}

	for _, b := range d.blocks {
		if b.header.kind != unstable.Table || !slices.Equal(b.header.key, name) {
			continue
		}

		list.after = lineEnd(src, b.header.end)

		for _, kv := range b.kvs {
			list.after = lineEnd(src, kv.end)

			if slices.Equal(kv.key, []string{key}) {
				list.after = kv.value + 1

				if !list.scan(src[:kv.end]) {
					return list, elsewhere
				}

				return list, nil
			}
		}

		if !found {
			return list, nil
		}
	}

	return list, elsewhere
}

// scan finds the strings of the array that starts right before after and ends src; false for
// one with anything else in it.
func (l *tomlList) scan(src []byte) bool {
	for i := l.after; i < len(src); i++ {
		switch src[i] {
		case '#':
			i = lineEnd(src, i)
		case '"', '\'':
			start, mark := i, src[i]
			for i++; i < len(src) && src[i] != mark; i++ {
				if src[i] == '\\' && mark == '"' {
					i++
				}
			}

			l.spans = append(l.spans, struct{ start, end int }{start, i + 1})
		}
	}

	// A multi-line string counts as three.
	return len(l.spans) == len(l.values)
}

// finish applies splices and verifies the result.
func (d *tomlDoc) finish(splices []splice, path []string, want any, set bool) ([]byte, error) {
	before, err := tomlSemantic(d.src)
	if err != nil {
		return nil, err
	}

	out, err := apply(d.src, splices)
	if err != nil {
		return nil, err
	}

	if err := verifyTOML(before, out, path, want, set); err != nil {
		return nil, err
	}

	return out, nil
}

// table appends `[name]`, the key-values of o, then each sub-table after a blank line.
func (d *tomlDoc) table(dst []byte, name []string, o *hujson.Object) ([]byte, error) {
	dst = append(tomlKeyPath(append(dst, '['), name), ']')
	dst = append(dst, d.nl...)

	type subTable struct {
		key string
		obj *hujson.Object
	}

	var subs []subTable

	for i := range o.Members {
		m := &o.Members[i]
		k := memberName(m)

		if sub, ok := m.Value.Value.(*hujson.Object); ok && !InlineTables[k] {
			subs = append(subs, subTable{key: k, obj: sub})

			continue
		}

		dst = append(tomlKey(dst, k), " = "...)

		var err error
		if dst, err = tomlValue(dst, m.Value); err != nil {
			return nil, err
		}

		dst = append(dst, d.nl...)
	}

	for _, s := range subs {
		var err error
		if dst, err = d.table(append(dst, d.nl...), append(name[:len(name):len(name)], s.key), s.obj); err != nil {
			return nil, err
		}
	}

	return dst, nil
}

// tomlValue appends v as an inline TOML value.
func tomlValue(dst []byte, v hujson.Value) ([]byte, error) {
	var err error

	switch t := v.Value.(type) {
	case *hujson.Object:
		if len(t.Members) == 0 {
			return append(dst, '{', '}'), nil
		}

		dst = append(dst, '{', ' ')

		for i := range t.Members {
			if i > 0 {
				dst = append(dst, ',', ' ')
			}

			dst = append(tomlKey(dst, memberName(&t.Members[i])), " = "...)
			if dst, err = tomlValue(dst, t.Members[i].Value); err != nil {
				return nil, err
			}
		}

		return append(dst, ' ', '}'), nil
	case *hujson.Array:
		dst = append(dst, '[')

		for i := range t.Elements {
			if i > 0 {
				dst = append(dst, ',', ' ')
			}

			if dst, err = tomlValue(dst, t.Elements[i]); err != nil {
				return nil, err
			}
		}

		return append(dst, ']'), nil
	}

	switch lit := literalOf(v); lit.Kind() {
	case '"':
		return quote(dst, lit.String(), true), nil
	case 'n':
		return nil, errTOMLNull
	default:
		return append(dst, lit...), nil
	}
}

// tomlKey appends k bare when it is made of letters, digits, '-' and '_', otherwise quoted.
func tomlKey(dst []byte, k string) []byte {
	bare := k != ""

	for i := 0; i < len(k) && bare; i++ {
		c := k[i]
		bare = c == '-' || c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
	}

	if bare {
		return append(dst, k...)
	}

	return quote(dst, k, true)
}

func tomlKeyPath(dst []byte, name []string) []byte {
	for i, k := range name {
		if i > 0 {
			dst = append(dst, '.')
		}

		dst = tomlKey(dst, k)
	}

	return dst
}
