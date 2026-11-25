package gateway

import (
	"path/filepath"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// legacyHeader is the comment hep's whole-file Codex profile started with.
const legacyHeader = "# Written by `hep gateway install`"

// legacyWholeFile reports a TOML file hep once owned whole (a stale file
// value of a file hep created), now managed key by key (items), that
// changed since hep wrote it: Codex writes its own settings into the
// profile it runs, and a person may add theirs.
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

// stripLegacyKeys removes from the old whole-file profile at path the
// header and the keys hep's old installer wrote, each only while it still
// holds hep's value; everything else in the file stays. `model` always
// stays: Codex's /model writes it too, so it may be the person's choice,
// and hep stops managing it.
func stripLegacyKeys(path string, content []byte) ([]byte, error) {
	provider := strings.TrimSuffix(filepath.Base(path), ".config.toml")
	ours := map[string]string{
		"model_provider":     provider,
		"model_catalog_json": filepath.Join(filepath.Dir(path), provider+".models.json"),
		"web_search":         "disabled",
	}

	after := content
	if first, rest, found := strings.Cut(string(content), "\n"); found && strings.HasPrefix(first, legacyHeader) {
		after = []byte(rest)
	}

	for key, want := range ours {
		value, present, err := edit.TOMLGetKey(after, key)
		if err != nil {
			return nil, err
		}

		var got string
		if !present || sonic.Unmarshal(value, &got) != nil || got != want {
			continue
		}

		if after, err = edit.TOMLDeleteKey(after, key); err != nil {
			return nil, err
		}
	}

	return after, nil
}
