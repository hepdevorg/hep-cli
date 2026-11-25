package gateway

import (
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// legacyHeader is the comment hep's whole-file Codex profile started with.
const legacyHeader = "# Written by `hep gateway install`"

// legacyWholeFile reports a TOML file hep once owned whole (a stale file
// value of a file hep created), now managed key by key (items), that
// changed since hep wrote it: Codex writes its own settings into the
// profile it runs.
func legacyWholeFile(stale ValueRecord, items []Item, content []byte) bool {
	if stale.Kind != KindFile || stale.Previous != nil || content == nil || digest(content) == stale.Hash {
		return false
	}

	for _, item := range items {
		if item.Kind != KindTOMLKey {
			return false
		}
	}

	return strings.HasPrefix(string(content), legacyHeader)
}

// stripTopLevelKeys removes the header comment and every top-level key
// (hep's, in its old whole-file profile) and keeps the tables.
func stripTopLevelKeys(content []byte) ([]byte, error) {
	var document map[string]any
	if err := toml.Unmarshal(content, &document); err != nil {
		return nil, err
	}

	after := []byte(strings.Join(strings.SplitAfter(string(content), "\n")[1:], ""))

	for key, value := range document {
		if _, table := value.(map[string]any); table {
			continue
		}

		var err error
		if after, err = edit.TOMLDeleteKey(after, key); err != nil {
			return nil, err
		}
	}

	return after, nil
}
