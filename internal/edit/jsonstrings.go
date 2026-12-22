package edit

import (
	"fmt"
	"slices"

	"github.com/tailscale/hujson"
)

// JSONStringGet finds a string in a JSON array: path is the array's object keys
// from the root, then the string.
func JSONStringGet(src []byte, path ...string) (canonicalValue []byte, found bool, err error) {
	if isBlank(src) {
		return nil, false, nil
	}

	_, array, i, err := findString(src, path)
	if err != nil || array == nil || i < 0 {
		return nil, false, err
	}

	return canonical(path[len(path)-1]), true, nil
}

// JSONStringAdd puts the string last in the array, unless it is there, and
// creates a missing array and its parents. The array's other elements stay byte
// for byte.
func JSONStringAdd(src []byte, path ...string) ([]byte, error) {
	keys, text := path[:len(path)-1], canonical(path[len(path)-1])
	created := slices.Concat([]byte{'['}, text, []byte{']'})

	if isBlank(src) {
		return JSONSet(src, created, keys...)
	}

	value, array, i, err := findString(src, path)

	switch {
	case err != nil:
		return nil, err
	case i >= 0:
		return src, nil
	case array != nil && !array.AfterExtra.IsStandard():
		return nil, fmt.Errorf("%w: comments in %q", ErrLayout, keys)
	case array == nil || len(array.Elements) == 0:
		return JSONSet(src, created, keys...)
	}

	last := array.Elements[len(array.Elements)-1]
	if !isBlank(src[last.EndOffset : value.EndOffset-1]) {
		return nil, fmt.Errorf("%w: a trailing comma or a comment in %q", ErrLayout, keys)
	}

	separator := []byte(", ")

	if firstOnLine(src, last.StartOffset) {
		separator = slices.Concat([]byte{','}, []byte(newline(src)), indentOf(src, last.StartOffset))
	}

	return editStrings(src, keys, splice{
		start: last.EndOffset, end: last.EndOffset, text: append(separator, text...),
	}, func(before []any) []any { return append(before, path[len(path)-1]) })
}

// JSONStringRemove removes the string from the array, one of them when it is
// there twice. With prune it also removes the array and its parents once empty,
// as JSONDeletePrune does.
func JSONStringRemove(src []byte, prune bool, path ...string) ([]byte, error) {
	if isBlank(src) {
		return src, nil
	}

	keys := path[:len(path)-1]

	value, array, i, err := findString(src, path)
	if err != nil || array == nil || i < 0 {
		return src, err
	}

	// A comment beside the string can be about either neighbour.
	for _, beside := range array.Elements[i:min(i+2, len(array.Elements))] {
		if !beside.BeforeExtra.IsStandard() || !beside.AfterExtra.IsStandard() {
			return nil, fmt.Errorf("%w: comments in %q", ErrLayout, keys)
		}
	}

	if !array.AfterExtra.IsStandard() {
		return nil, fmt.Errorf("%w: comments in %q", ErrLayout, keys)
	}

	if len(array.Elements) == 1 {
		if prune {
			return JSONDeletePrune(src, keys...)
		}

		return editStrings(src, keys, splice{start: value.StartOffset, end: value.EndOffset, text: []byte("[]")},
			func([]any) []any { return []any{} })
	}

	cut := splice{start: array.Elements[i].StartOffset}
	if i > 0 {
		cut.start, cut.end = array.Elements[i-1].EndOffset, array.Elements[i].EndOffset
	} else {
		cut.end = array.Elements[1].StartOffset
	}

	return editStrings(src, keys, cut, func(before []any) []any { return slices.Delete(before, i, i+1) })
}

// editStrings applies one splice to the array at keys and verifies that it
// turned the array into what want makes of it and changed nothing else.
func editStrings(src []byte, keys []string, change splice, want func(before []any) []any) ([]byte, error) {
	before, err := jsonSemantic(src)
	if err != nil {
		return nil, err
	}

	found, _ := lookup(before, keys)

	array, ok := found.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: %q is not an array", ErrLayout, keys)
	}

	out, err := apply(src, []splice{change})
	if err != nil {
		return nil, err
	}

	return out, verifyJSON(src, out, keys, want(slices.Clone(array)), true)
}

// findString is the array at path without its last key (nil when absent), and
// the index of the string that is that last key (-1 when absent).
func findString(src []byte, path []string) (*hujson.Value, *hujson.Array, int, error) {
	if len(path) < 2 {
		return nil, nil, -1, errEmptyPath
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, nil, -1, err
	}

	keys := path[:len(path)-1]

	at, depth, idx, err := d.walk(keys)
	if err != nil {
		return nil, nil, -1, err
	}

	if idx < 0 || depth < len(keys)-1 {
		return nil, nil, -1, nil
	}

	value := &at.obj.Members[idx].Value

	array, ok := value.Value.(*hujson.Array)
	if !ok {
		return nil, nil, -1, fmt.Errorf("%w: %q is not an array", ErrLayout, keys)
	}

	return value, array, slices.IndexFunc(array.Elements, func(element hujson.Value) bool {
		return fromHuJSON(element) == any(path[len(path)-1])
	}), nil
}
