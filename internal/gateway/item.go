package gateway

import (
	"bytes"
	"fmt"
	"io/fs"
	"slices"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// Kind is how hep edits a managed value.
type Kind string

const (
	// KindJSON is a member of a JSON (or JSONC) document; Path holds the
	// object keys from the root.
	KindJSON Kind = "json"
	// KindJSONItems is the elements of a top-level JSON array that Path
	// selects (edit.NewItemSelector); the value is an array of them.
	KindJSONItems Kind = "json-items"
	// KindJSONString is one string in a JSON array: Path holds the array's
	// object keys from the root, then the string.
	KindJSONString Kind = "json-string"
	// KindYAML is the entry Path[1] of the top-level YAML mapping Path[0].
	KindYAML Kind = "yaml"
	// KindTOMLTable is a TOML table and its sub-tables; Path is the name.
	KindTOMLTable Kind = "toml-table"
	// KindTOMLKey is a top-level TOML key; Path is the one key.
	KindTOMLKey Kind = "toml-key"
	// KindFile is a whole file hep owns; Value is its content.
	KindFile Kind = "file"
)

// Item is one value hep wants in one file.
type Item struct {
	File string
	Kind Kind
	Path []string
	// Value is standard JSON, or the file content for KindFile.
	Value []byte
	// Mode is the mode of a file hep creates.
	Mode fs.FileMode
	// Secret values are never shown in diffs or kept as previous values.
	Secret bool
	// Yields values are the person's once they change them (yields).
	Yields bool
}

func (it Item) record() ValueRecord {
	return ValueRecord{Kind: it.Kind, Path: it.Path, Secret: it.Secret, Yields: it.Yields}
}

// yields reports whether a person's change of the value makes it theirs: hep
// then neither overwrites, restores nor reports it.
func (v ValueRecord) yields() bool {
	return v.Yields || v.claudeContext()
}

// claudeContext reports whether v is Claude Code's context window.
func (v ValueRecord) claudeContext() bool {
	return v.Kind == KindJSON && slices.Equal(v.Path, []string{"env", claudeContextVariable})
}

// yields reports whether all hep has in the file are values that yield, so a
// file that is gone lacks nothing.
func (r *FileRecord) yields() bool {
	return !slices.ContainsFunc(r.Values, func(v ValueRecord) bool { return !v.yields() })
}

// getValue reads the canonical form of the value r names in src.
func getValue(r ValueRecord, src []byte) ([]byte, bool, error) {
	switch r.Kind {
	case KindJSON:
		return edit.JSONGet(src, r.Path...)
	case KindJSONItems:
		selector, err := edit.NewItemSelector(r.Path)
		if err != nil {
			return nil, false, err
		}

		return edit.JSONItemsGet(src, selector)
	case KindJSONString:
		return edit.JSONStringGet(src, r.Path...)
	case KindYAML:
		if len(r.Path) != 2 {
			return nil, false, fmt.Errorf("invalid YAML path %q", r.Path)
		}

		return edit.YAMLGet(src, r.Path[0], r.Path[1])
	case KindTOMLTable:
		return edit.TOMLGetTable(src, r.Path...)
	case KindTOMLKey:
		if len(r.Path) != 1 {
			return nil, false, fmt.Errorf("invalid TOML key %q", r.Path)
		}

		return edit.TOMLGetKey(src, r.Path[0])
	case KindFile:
		return src, src != nil, nil
	default:
		return nil, false, fmt.Errorf("unknown value kind %q", r.Kind)
	}
}

// setValue writes value (standard JSON, or file content) at r in src.
func setValue(r ValueRecord, src, value []byte) ([]byte, error) {
	switch r.Kind {
	case KindJSON:
		return edit.JSONSet(src, value, r.Path...)
	case KindJSONItems:
		selector, err := edit.NewItemSelector(r.Path)
		if err != nil {
			return nil, err
		}

		return edit.JSONItemsSet(src, value, selector)
	case KindJSONString:
		return edit.JSONStringAdd(src, r.Path...)
	case KindYAML:
		return edit.YAMLSet(src, r.Path[0], r.Path[1], value)
	case KindTOMLTable:
		return edit.TOMLSetTable(src, value, r.Path...)
	case KindTOMLKey:
		return edit.TOMLSetKey(src, r.Path[0], value)
	case KindFile:
		return bytes.Clone(value), nil
	default:
		return nil, fmt.Errorf("unknown value kind %q", r.Kind)
	}
}

// deleteValue removes r from src. A whole file becomes nil.
func deleteValue(r ValueRecord, src []byte) ([]byte, error) {
	switch r.Kind {
	case KindJSON:
		if r.Prune {
			return edit.JSONDeletePrune(src, r.Path...)
		}

		return edit.JSONDelete(src, r.Path...)
	case KindJSONItems:
		selector, err := edit.NewItemSelector(r.Path)
		if err != nil {
			return nil, err
		}

		return edit.JSONItemsDelete(src, r.Prune, selector)
	case KindJSONString:
		return edit.JSONStringRemove(src, r.Prune, r.Path...)
	case KindYAML:
		return edit.YAMLDelete(src, r.Path[0], r.Path[1])
	case KindTOMLTable:
		return edit.TOMLDeleteTable(src, r.Path...)
	case KindTOMLKey:
		return edit.TOMLDeleteKey(src, r.Path[0])
	case KindFile:
		return nil, nil
	default:
		return nil, fmt.Errorf("unknown value kind %q", r.Kind)
	}
}

// parent is the JSON object or array that holds the value; nil for the document
// itself and in other formats, whose editors remove what is left empty.
func (v ValueRecord) parent() []string {
	switch v.Kind {
	case KindJSONItems:
		return v.Path[:1]
	case KindJSON, KindJSONString:
		if len(v.Path) > 1 {
			return v.Path[:len(v.Path)-1]
		}
	}

	return nil
}

// parentMissing reports whether a JSON value's parent object or array is
// absent, so removing the value later also removes the parents hep created.
func parentMissing(r ValueRecord, src []byte) (bool, error) {
	parent := r.parent()
	if parent == nil {
		return false, nil
	}

	_, found, err := edit.JSONGet(src, parent...)

	return !found, err
}
