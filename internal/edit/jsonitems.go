package edit

import (
	"errors"
	"fmt"

	"github.com/tailscale/hujson"
)

// JSONItemsGet returns, as a canonical array, the elements of the top-level
// array key that are objects whose string field is want. None is not found.
func JSONItemsGet(src []byte, key, field, want string) (canonicalValue []byte, found bool, err error) {
	if isBlank(src) {
		return nil, false, nil
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, false, err
	}

	_, _, array, err := d.array(key)
	if err != nil || array == nil {
		return nil, false, err
	}

	var items []any

	for i := range array.Elements {
		if value := fromHuJSON(array.Elements[i]); itemIs(value, field, want) {
			items = append(items, value)
		}
	}

	if len(items) == 0 {
		return nil, false, nil
	}

	return canonical(items), true, nil
}

// JSONItemsSet replaces the elements JSONItemsGet reads with those of value
// (a standard JSON array): in place of the first one, or at the end. Every
// other element stays byte for byte. It creates a missing array. A key that
// is not an array, or one with comments between its elements, is ErrLayout.
func JSONItemsSet(src, value []byte, key, field, want string) ([]byte, error) {
	parsed, err := parseValue(value)
	if err != nil {
		return nil, err
	}

	items, ok := parsed.Value.(*hujson.Array)
	if !ok {
		return nil, errInvalidJSON
	}

	for i := range items.Elements {
		if !itemIs(fromHuJSON(items.Elements[i]), field, want) {
			return nil, fmt.Errorf("edit: an element of %s has another %s", key, field)
		}
	}

	if isBlank(src) {
		return JSONSet(src, value, key)
	}

	d, err := parseJSONC(src)
	if err != nil {
		return nil, err
	}

	obj, idx, array, err := d.array(key)
	if err != nil {
		return nil, err
	}

	if array == nil {
		return JSONSet(src, value, key)
	}

	if !array.AfterExtra.IsStandard() {
		return nil, fmt.Errorf("%w: comments in %q", ErrLayout, key)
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
			return nil, fmt.Errorf("%w: comments in %q", ErrLayout, key)
		}

		decoded := fromHuJSON(*element)
		current = append(current, decoded)

		if !itemIs(decoded, field, want) {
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

	return out, verifyJSON(src, out, []string{key}, wanted, true)
}

// JSONItemsDelete removes the elements JSONItemsGet reads. With prune it
// also removes an array left empty, as JSONDeletePrune does.
func JSONItemsDelete(src []byte, prune bool, key, field, want string) ([]byte, error) {
	if _, found, err := JSONItemsGet(src, key, field, want); err != nil || !found {
		return src, err
	}

	out, err := JSONItemsSet(src, []byte("[]"), key, field, want)
	if err != nil || !prune {
		return out, err
	}

	if left, _, err := JSONGet(out, key); err != nil || string(left) != "[]" {
		return out, err
	}

	return JSONDeletePrune(out, key)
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

func itemIs(value any, field, want string) bool {
	object, ok := value.(map[string]any)

	return ok && object[field] == want
}
