package edit

import (
	"errors"
	"fmt"

	"github.com/tailscale/hujson"
)

// ItemSelector selects the elements of the top-level JSON array Array that
// are objects whose string field Field is Value.
type ItemSelector struct{ Array, Field, Value string }

// NewItemSelector reads a selector from path: its array, field and value.
func NewItemSelector(path []string) (ItemSelector, error) {
	if len(path) != 3 {
		return ItemSelector{}, fmt.Errorf("invalid JSON array path %q", path)
	}

	return ItemSelector{Array: path[0], Field: path[1], Value: path[2]}, nil
}

func (s ItemSelector) matches(value any) bool {
	object, ok := value.(map[string]any)

	return ok && object[s.Field] == s.Value
}

// JSONItemsGet returns the elements s selects as a canonical array. None is
// not found.
func JSONItemsGet(src []byte, s ItemSelector) (canonicalValue []byte, found bool, err error) {
	if isBlank(src) {
		return nil, false, nil
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, false, err
	}

	_, _, array, err := d.array(s.Array)
	if err != nil || array == nil {
		return nil, false, err
	}

	var items []any

	for i := range array.Elements {
		if value := fromHuJSON(array.Elements[i]); s.matches(value) {
			items = append(items, value)
		}
	}

	if len(items) == 0 {
		return nil, false, nil
	}

	return canonical(items), true, nil
}

// JSONItemsSet replaces the elements s selects with those of value (a
// standard JSON array): in place of the first one, or at the end. Every
// other element stays byte for byte. It creates a missing array. A key that
// is not an array, or one with comments between its elements, is ErrLayout.
func JSONItemsSet(src, value []byte, s ItemSelector) ([]byte, error) {
	parsed, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	items, ok := parsed.Value.(*hujson.Array)
	if !ok {
		return nil, errInvalidJSON
	}

	for i := range items.Elements {
		if !s.matches(fromHuJSON(items.Elements[i])) {
			return nil, fmt.Errorf("edit: an element of %s has another %s", s.Array, s.Field)
		}
	}

	if isBlank(src) {
		return JSONSet(src, value, s.Array)
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, err
	}

	obj, idx, array, err := d.array(s.Array)
	if err != nil {
		return nil, err
	}

	if array == nil {
		return JSONSet(src, value, s.Array)
	}

	if !array.AfterExtra.IsStandard() {
		return nil, fmt.Errorf("%w: comments in %q", ErrLayout, s.Array)
	}

	outer := string(indentOf(src, obj.obj.Members[idx].Name.StartOffset))
	inner := outer + d.unit

	var (
		texts   [][]byte
		wanted  = []any{}
		current []any
		placed  bool
	)

	place := func() {
		for i := range items.Elements {
			texts = append(texts, d.render(nil, items.Elements[i], inner, true))
			wanted = append(wanted, fromHuJSON(items.Elements[i]))
		}

		placed = true
	}

	for i := range array.Elements {
		element := &array.Elements[i]
		if !element.BeforeExtra.IsStandard() || !element.AfterExtra.IsStandard() {
			return nil, fmt.Errorf("%w: comments in %q", ErrLayout, s.Array)
		}

		decoded := fromHuJSON(*element)
		current = append(current, decoded)

		if !s.matches(decoded) {
			texts = append(texts, src[element.StartOffset:element.EndOffset])
			wanted = append(wanted, decoded)
		} else if !placed {
			place()
		}
	}

	if !placed {
		place()
	}

	if string(canonical(current)) == string(canonical(wanted)) {
		return src, nil
	}

	text := []byte("[")

	for i, element := range texts {
		if i > 0 {
			text = append(text, ',')
		}

		text = append(append(append(text, d.nl...), inner...), element...)
	}

	if len(texts) > 0 {
		text = append(append(text, d.nl...), outer...)
	}

	span := &obj.obj.Members[idx].Value

	out, err := apply(src, []splice{{start: span.StartOffset, end: span.EndOffset, text: append(text, ']')}})
	if err != nil {
		return nil, err
	}

	return out, verifyJSON(src, out, []string{s.Array}, wanted, true)
}

// JSONItemsDelete removes the elements s selects. With prune it also removes
// an array left empty, as JSONDeletePrune does.
func JSONItemsDelete(src []byte, prune bool, s ItemSelector) ([]byte, error) {
	if _, found, err := JSONItemsGet(src, s); err != nil || !found {
		return src, err
	}

	out, err := JSONItemsSet(src, []byte("[]"), s)
	if err != nil || !prune {
		return out, err
	}

	if left, _, err := JSONGet(out, s.Array); err != nil || string(left) != "[]" {
		return out, err
	}

	return JSONDeletePrune(out, s.Array)
}

// array finds the top-level array key: nil when the key is absent.
func (d *jsonDoc) array(key string) (jsonObject, int, *hujson.Array, error) {
	obj, _, idx, err := d.walk([]string{key})

	switch {
	case errors.Is(err, errNotObject):
		return obj, idx, nil, fmt.Errorf("%w: the document is not an object", ErrLayout)
	case err != nil || idx < 0:
		return obj, idx, nil, err
	}

	array, ok := obj.obj.Members[idx].Value.Value.(*hujson.Array)
	if !ok {
		return obj, idx, nil, fmt.Errorf("%w: %q is not an array", ErrLayout, key)
	}

	return obj, idx, array, nil
}
