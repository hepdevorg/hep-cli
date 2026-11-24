package edit

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tailscale/hujson"
)

// Canonical returns value (standard JSON) as compact JSON with object keys sorted and
// numbers in one spelling (1, 1.0 and 1e0 are all 1), the form the Get functions return,
// so a caller can compare or hash what it is about to write with what a file holds.
func Canonical(value []byte) ([]byte, error) {
	v, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	return canonical(fromHuJSON(v)), nil
}

// parseValue parses a caller's standard JSON value.
func parseValue(value []byte) (hujson.Value, error) {
	if !json.Valid(value) {
		return hujson.Value{}, errInvalidJSON
	}

	v, err := hujson.Parse(value)
	if err != nil {
		return hujson.Value{}, fmt.Errorf("edit: parse value: %w", err)
	}

	return v, nil
}

// literalOf returns the literal a hujson value holds, or nil for objects and arrays.
func literalOf(v hujson.Value) hujson.Literal {
	lit, ok := v.Value.(hujson.Literal)
	if !ok {
		return nil
	}

	return lit
}

// memberName returns the decoded name of an object member.
func memberName(m *hujson.ObjectMember) string {
	return literalOf(m.Name).String()
}

// fromHuJSON converts a parsed JSON value into the generic form canonical encodes:
// map[string]any, []any, string, json.Number, bool or nil. Duplicate names keep the last.
func fromHuJSON(v hujson.Value) any {
	switch t := v.Value.(type) {
	case *hujson.Object:
		m := make(map[string]any, len(t.Members))
		for i := range t.Members {
			m[memberName(&t.Members[i])] = fromHuJSON(t.Members[i].Value)
		}

		return m
	case *hujson.Array:
		a := make([]any, len(t.Elements))
		for i := range t.Elements {
			a[i] = fromHuJSON(t.Elements[i])
		}

		return a
	case hujson.Literal:
		switch t.Kind() {
		case '"':
			return t.String()
		case '0':
			return json.Number(t)
		case 't':
			return true
		case 'f':
			return false
		}
	}

	return nil
}

// fromDecoded converts a value decoded by the YAML or TOML library into the generic form.
func fromDecoded(v any) (any, error) {
	switch t := v.(type) {
	case nil, bool, string:
		return t, nil
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			g, err := fromDecoded(e)
			if err != nil {
				return nil, err
			}

			m[k] = g
		}

		return m, nil
	case map[any]any:
		m := make(map[string]any, len(t))
		for k, e := range t {
			g, err := fromDecoded(e)
			if err != nil {
				return nil, err
			}

			m[fmt.Sprint(k)] = g
		}

		return m, nil
	case []any:
		a := make([]any, len(t))
		for i, e := range t {
			g, err := fromDecoded(e)
			if err != nil {
				return nil, err
			}

			a[i] = g
		}

		return a, nil
	case int:
		return json.Number(strconv.Itoa(t)), nil
	case int64:
		return json.Number(strconv.FormatInt(t, 10)), nil
	case uint64:
		return json.Number(strconv.FormatUint(t, 10)), nil
	case float64:
		if math.IsInf(t, 0) || math.IsNaN(t) {
			return nil, fmt.Errorf("edit: %v has no JSON form", t)
		}

		return json.Number(formatFloat(t)), nil
	case time.Time:
		return t.Format(time.RFC3339Nano), nil
	case fmt.Stringer:
		return t.String(), nil
	default:
		return nil, fmt.Errorf("edit: unsupported decoded value %T", v)
	}
}

// canonical encodes a generic value as compact JSON with sorted object keys.
func canonical(v any) []byte {
	return appendCanonical(nil, v)
}

func appendCanonical(dst []byte, v any) []byte {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}

		slices.Sort(keys)

		dst = append(dst, '{')

		for i, k := range keys {
			if i > 0 {
				dst = append(dst, ',')
			}

			dst = quote(dst, k, false)
			dst = append(dst, ':')
			dst = appendCanonical(dst, t[k])
		}

		return append(dst, '}')
	case []any:
		dst = append(dst, '[')

		for i, e := range t {
			if i > 0 {
				dst = append(dst, ',')
			}

			dst = appendCanonical(dst, e)
		}

		return append(dst, ']')
	case string:
		return quote(dst, t, false)
	case json.Number:
		return append(dst, normalizeNumber(string(t))...)
	case bool:
		return strconv.AppendBool(dst, t)
	default:
		return append(dst, "null"...)
	}
}

// normalizeNumber spells a number the one way canonical uses.
func normalizeNumber(s string) string {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return strconv.FormatInt(i, 10)
	}

	if u, err := strconv.ParseUint(s, 10, 64); err == nil {
		return strconv.FormatUint(u, 10)
	}

	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}

	return formatFloat(f)
}

func formatFloat(f float64) string {
	switch {
	case f == 0:
		return "0"
	case f == math.Trunc(f) && math.Abs(f) < 1e21:
		return strconv.FormatFloat(f, 'f', -1, 64)
	default:
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
}

// quote appends s as a double-quoted string using the escapes JSON, YAML and TOML share.
// Control characters are always escaped; with printable, so is every other rune Go does
// not consider printable (YAML and TOML forbid some of them raw). Invalid UTF-8 becomes
// U+FFFD.
func quote(dst []byte, s string, printable bool) []byte {
	dst = append(dst, '"')

	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			i++

			switch {
			case c == '"' || c == '\\':
				dst = append(dst, '\\', c)
			case c == '\n':
				dst = append(dst, '\\', 'n')
			case c == '\r':
				dst = append(dst, '\\', 'r')
			case c == '\t':
				dst = append(dst, '\\', 't')
			case c < 0x20 || (printable && c == 0x7f):
				dst = appendHex(append(dst, '\\', 'u'), rune(c), 4)
			default:
				dst = append(dst, c)
			}

			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])

		switch {
		case r == utf8.RuneError && size == 1:
			dst = append(dst, `\uFFFD`...)
		case printable && !unicode.IsPrint(r) && r > 0xffff:
			dst = appendHex(append(dst, '\\', 'U'), r, 8)
		case printable && !unicode.IsPrint(r):
			dst = appendHex(append(dst, '\\', 'u'), r, 4)
		default:
			dst = append(dst, s[i:i+size]...)
		}

		i += size
	}

	return append(dst, '"')
}

// appendHex appends r as n upper-case hex digits.
func appendHex(dst []byte, r rune, n int) []byte {
	const hex = "0123456789ABCDEF"

	for shift := 4 * (n - 1); shift >= 0; shift -= 4 {
		dst = append(dst, hex[(r>>shift)&0xf])
	}

	return dst
}

// lookup returns the value at path in a generic document.
func lookup(root map[string]any, path []string) (any, bool) {
	var cur any = root

	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}

		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}

	return cur, true
}

// prune deletes path from a generic document, then every ancestor on the path left an
// empty map or null.
func prune(m map[string]any, path []string) {
	if len(path) == 1 {
		delete(m, path[0])

		return
	}

	child, ok := m[path[0]]
	if !ok {
		return
	}

	if cm, isMap := child.(map[string]any); isMap {
		prune(cm, path[1:])

		if len(cm) == 0 {
			delete(m, path[0])
		}

		return
	}

	if child == nil {
		delete(m, path[0])
	}
}

// verify checks an edit on generic documents: after holds want at path (set) or nothing
// there (delete), and apart from path and the empty ancestors along it, before and after
// hold the same.
func verify(format string, before, after map[string]any, path []string, want any, set bool) error {
	got, found := lookup(after, path)

	switch {
	case set && (!found || string(canonical(got)) != string(canonical(want))):
		return errMismatch(format)
	case !set && found:
		return errMismatch(format)
	}

	prune(before, path)
	prune(after, path)

	if string(canonical(before)) != string(canonical(after)) {
		return errMismatch(format)
	}

	return nil
}
