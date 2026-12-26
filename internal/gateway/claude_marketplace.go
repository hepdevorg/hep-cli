package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/edit"
)

// claudeFormerRepo is where the hepos marketplace was before
// ClaudeMarketplaceRepo. Claude Code cannot update a marketplace from it.
const claudeFormerRepo = "hepdevorg/hep-plugin"

// marketplaceRepo is the GitHub repository that source names, as Claude
// Code's settings and records hold it: by name or by address ("" for none).
func marketplaceRepo(source map[string]any) string {
	for _, key := range []string{"repo", "url"} {
		address, ok := source[key].(string)
		if !ok {
			continue
		}

		address = strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(address, "/"), ".git"))
		for _, host := range []string{"https://github.com/", "ssh://git@github.com/", "git@github.com:"} {
			address = strings.TrimPrefix(address, host)
		}

		return address
	}

	return ""
}

// formerMarketplace reports whether source is the former repository.
func formerMarketplace(source map[string]any) bool {
	return marketplaceRepo(source) == claudeFormerRepo
}

// currentRepo reports whether source is ClaudeMarketplaceRepo.
func currentRepo(source map[string]any) bool { return marketplaceRepo(source) == ClaudeMarketplaceRepo }

// marketplaceSource is the source of a marketplace's entry (nil without one).
func marketplaceSource(entry any) map[string]any {
	fields, ok := entry.(map[string]any)
	if !ok {
		return nil
	}

	source, ok := fields["source"].(map[string]any)
	if !ok {
		return nil
	}

	return source
}

// claudeMarketplacePath is the marketplace's entry in Claude Code's settings.
var claudeMarketplacePath = []string{"extraKnownMarketplaces", ClaudeMarketplace}

// knownMarketplace is the source Claude Code added the hepos marketplace
// from, as it records next to its user settings file (nil when it has not).
func knownMarketplace(settings string) (map[string]any, error) {
	path := filepath.Join(filepath.Dir(settings), "plugins", "known_marketplaces.json")

	content, exists, _, err := readFile(path)
	if err != nil || !exists {
		return nil, err
	}

	source, _, err := marketplaceIn(content, ClaudeMarketplace)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	return source, nil
}

// claudeMarketplaces are the hepos marketplace's sources in the settings content
// of the file at settings, and where Claude Code added it from.
func claudeMarketplaces(settings string, content []byte) (declared, known map[string]any, err error) {
	if declared, _, err = marketplaceIn(content, claudeMarketplacePath...); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", settings, err)
	}

	known, err = knownMarketplace(settings)

	return declared, known, err
}

// ownClaudeMarketplace reports whether a marketplace with these sources (nil for
// none) is the person's own (ClaudeRegistration.Own). One from the former
// repository is not: hep moves it.
func ownClaudeMarketplace(declared, known map[string]any) bool {
	if formerMarketplace(declared) || formerMarketplace(known) {
		return false
	}

	return slices.ContainsFunc([]map[string]any{declared, known}, func(source map[string]any) bool {
		return source != nil && (!currentRepo(source) || marketplacePin(source) != "")
	})
}

// marketplacePin is the tag or commit source is kept at; "" for none.
func marketplacePin(source map[string]any) string {
	if ref, ok := source["ref"].(string); ok && pinned(ref) {
		return ref
	}

	return ""
}

// releaseClaudePlugin is install without the plugin's settings where the
// marketplace is the person's own by now: what they changed stays, and so does
// the enabled plugin. An entry still as hep wrote it goes, or is again the one
// Claude Code added it from: with any other, it does not load the plugin.
func releaseClaudePlugin(install *Install) (*Install, error) {
	if install == nil || install.Harness != "claude-code" || install.Product != ProductGateway {
		return install, nil
	}

	released := *install
	released.Files = maps.Clone(install.Files)

	for path, record := range install.Files {
		if !slices.ContainsFunc(record.Values, claudePluginValue) {
			continue
		}

		content, _, _, err := readFile(path)
		if err != nil {
			return nil, err
		}

		declared, known, err := claudeMarketplaces(path, content)
		if err != nil {
			return nil, err
		}

		if !ownClaudeMarketplace(declared, known) {
			continue
		}

		file := *record
		file.Values = nil

		for _, value := range record.Values {
			if claudePluginValue(value) {
				current, present, err := getValue(value, content)
				if err != nil {
					return nil, layoutError(path, err)
				}

				if !slices.Equal(value.Path, claudeMarketplacePath) || !present || digest(current) != value.Hash {
					continue
				}

				if value.Previous != nil {
					var entry any
					if err = sonic.ConfigStd.Unmarshal([]byte(*value.Previous), &entry); err != nil ||
						!reflect.DeepEqual(marketplaceSource(entry), known) {
						value.Previous = nil
					}
				}
			}

			file.Values = append(file.Values, value)
		}

		released.Files[path] = &file
	}

	return &released, nil
}

// marketplaceIn is the source of the marketplace's entry at path in content,
// and whether the entry sets autoUpdate.
func marketplaceIn(content []byte, path ...string) (source map[string]any, auto bool, err error) {
	raw, found, err := edit.JSONGet(content, path...)
	if err != nil || !found {
		return nil, false, err
	}

	var entry map[string]any
	if err = sonic.ConfigStd.Unmarshal(raw, &entry); err != nil {
		return nil, false, err
	}

	_, auto = entry["autoUpdate"]

	return marketplaceSource(entry), auto, nil
}

// claudeMarketplaceValue is the marketplace's entry as hep writes it.
func claudeMarketplaceValue(source map[string]any) map[string]any {
	return map[string]any{"source": source, "autoUpdate": true}
}

// movedMarketplace reports whether value, as hep recorded it, is the hepos
// marketplace's entry from before a move, and content differs from it only
// because of the move, which was cut short or made by hand: the entry is
// gone while Claude Code still has the marketplace, or it is the one Claude
// Code or hep writes for ClaudeMarketplaceRepo. Any other change is a person's.
func movedMarketplace(settings string, value ValueRecord, content []byte) bool {
	if value.Kind != KindJSON || !slices.Equal(value.Path, claudeMarketplacePath) {
		return false
	}

	known, err := knownMarketplace(settings)
	if err != nil || (!currentRepo(known) && !formerMarketplace(known)) {
		return false
	}

	// What hep writes, for the marketplace Claude Code adds and for the one it has.
	var wrote []byte

	for _, source := range []map[string]any{known, {"source": "github", "repo": ClaudeMarketplaceRepo}} {
		if !currentRepo(source) {
			continue
		}

		if wrote, err = sonic.ConfigStd.Marshal(claudeMarketplaceValue(source)); err != nil {
			return false
		}

		if wrote, err = canonical(value, wrote); err != nil || digest(wrote) == value.Hash {
			return false
		}
	}

	current, found, err := getValue(value, content)
	if err != nil || !found || bytes.Equal(current, wrote) {
		return err == nil
	}

	declared, auto, err := marketplaceIn(content, claudeMarketplacePath...)

	return err == nil && !auto && currentRepo(known) && reflect.DeepEqual(declared, known)
}

// currentMarketplace is content, settings hep is about to restore, with the
// marketplace's entry naming the source Claude Code has it from by now. An
// entry from before the move names the former repository, for which Claude
// Code would stop loading the plugins.
func currentMarketplace(settings string, content []byte) ([]byte, error) {
	declared, _, err := marketplaceIn(content, claudeMarketplacePath...)
	if err != nil || !formerMarketplace(declared) {
		return content, nil //nolint:nilerr // Not settings hep reads: restored as they were.
	}

	known, err := knownMarketplace(settings)
	if err != nil || known == nil || formerMarketplace(known) {
		return content, err
	}

	source, err := sonic.ConfigStd.Marshal(known)
	if err != nil {
		return nil, err
	}

	return edit.JSONSet(content, source, append(slices.Clone(claudeMarketplacePath), "source")...)
}

// ClaudeMarketplaceMove is a move of the hepos marketplace in progress: its
// entry is out of Claude Code's user settings. A copy of them stays in hep's
// backups until the move ends.
type ClaudeMarketplaceMove struct {
	path          string
	backup        string
	before, after []byte
	entry         []byte
}

// BeginClaudeMarketplaceMove takes the hepos marketplace's entry out of
// Claude Code's user settings. Claude Code refuses to add a marketplace from
// another source than its entry names, and stops loading the plugins of one
// it added from another source than its entry names. Without an entry it does
// both, so a move that fails, or is cut short, leaves the plugins working.
func (s *Service) BeginClaudeMarketplaceMove(home string) (*ClaudeMarketplaceMove, error) {
	path, err := ClaudeUserSettings(s.Source, home)
	if err != nil {
		return nil, err
	}

	move := &ClaudeMarketplaceMove{path: path}

	content, exists, _, err := readFile(path)
	if err != nil || !exists {
		return move, err
	}

	entry, found, err := edit.JSONGet(content, claudeMarketplacePath...)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}

	if !found {
		return move, nil
	}

	after, err := edit.JSONDeletePrune(content, claudeMarketplacePath...)
	if err != nil {
		return nil, err
	}

	if move.backup, err = backupName(s.Dir, path, s.Now()); err != nil {
		return nil, err
	}

	if err = writeFile(move.backup, content, 0o600, nil); err != nil {
		return nil, err
	}

	move.before, move.after, move.entry = content, after, entry

	if err = editSettings(path, func(now []byte) ([]byte, error) {
		if !bytes.Equal(now, content) {
			return nil, errStale
		}

		return after, nil
	}); err != nil {
		return nil, errors.Join(err, os.Remove(move.backup))
	}

	return move, nil
}

// Undo puts the entry back: the very file from before while nobody changed
// it since.
func (m *ClaudeMarketplaceMove) Undo() error {
	return m.end(func(now []byte) ([]byte, error) {
		if bytes.Equal(now, m.after) {
			return m.before, nil
		}

		return edit.JSONSet(now, m.entry, claudeMarketplacePath...)
	})
}

// Finish sets autoUpdate as it was in the entry Claude Code wrote, which
// leaves it out, and writes that entry when Claude Code was stopped before.
func (m *ClaudeMarketplaceMove) Finish() error {
	return m.end(func(now []byte) ([]byte, error) {
		if declared, _, err := marketplaceIn(now, claudeMarketplacePath...); err != nil {
			return nil, err
		} else if declared == nil {
			known, err := knownMarketplace(m.path)
			if err != nil {
				return nil, err
			}

			source, err := sonic.ConfigStd.Marshal(known)
			if err != nil {
				return nil, err
			}

			if now, err = edit.JSONSet(
				now,
				source,
				append(slices.Clone(claudeMarketplacePath), "source")...); err != nil {
				return nil, err
			}
		}

		auto, found, err := edit.JSONGet(m.entry, "autoUpdate")
		if err != nil || !found {
			return now, err
		}

		return edit.JSONSet(now, auto, append(slices.Clone(claudeMarketplacePath), "autoUpdate")...)
	})
}

// end applies change to the settings and drops their copy; both only when
// Begin took an entry out.
func (m *ClaudeMarketplaceMove) end(change func([]byte) ([]byte, error)) error {
	if m.entry == nil {
		return nil
	}

	if err := editSettings(m.path, change); err != nil {
		return fmt.Errorf("%w; the settings from before are in %s", err, m.backup)
	}

	return os.Remove(m.backup)
}

// editSettings rewrites the settings file at path, if there is one, with
// change's result.
func editSettings(path string, change func([]byte) ([]byte, error)) error {
	content, exists, mode, err := readFile(path)
	if err != nil || !exists {
		return err
	}

	after, err := change(content)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	if bytes.Equal(after, content) {
		return nil
	}

	return writeFile(path, after, mode, func() error {
		now, _, _, err := readFile(path)
		if err == nil && !bytes.Equal(now, content) {
			err = fmt.Errorf("%s %w", path, errStale)
		}

		return err
	})
}
