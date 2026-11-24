package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Change is one file hep will write or remove.
type Change struct {
	record *FileRecord
	Path   string
	Before []byte
	After  []byte
	// Restore names the backup an uninstall restores byte for byte; it is
	// removed once restored.
	Restore string
	Mode    fs.FileMode
	Existed bool
	// Delete removes the file (hep created it).
	Delete bool
	// Secret changes are never shown in a diff.
	Secret bool
}

// conflicts collects managed values a person changed.
type conflicts []string

func (c conflicts) err(action string) error {
	if len(c) == 0 {
		return nil
	}

	return exit.New(exit.Conflict, fmt.Sprintf(
		"%s would overwrite changes made since hep wrote them:\n  %s\nre-run with --force to %s anyway",
		action, strings.Join(c, "\n  "), action))
}

func layoutError(path string, err error) error {
	if errors.Is(err, edit.ErrLayout) {
		return exit.With(exit.Blocked, fmt.Errorf(
			"%s defines the hepos provider in a layout hep cannot edit safely (%w); move or remove it by hand",
			path, err))
	}

	return fmt.Errorf("%s: %w", path, err)
}

func describe(path string, v ValueRecord) string {
	if v.Kind == KindFile {
		return path
	}

	return path + " " + strings.Join(v.Path, ".")
}

// planInstall computes the changes that make the files hold items, against
// the previous install record (nil on a first install), and the file records
// to store once applied.
func planInstall(previous *Install, items []Item, force bool) ([]*Change, map[string]*FileRecord, error) {
	var (
		order   []string
		byFile  = map[string][]Item{}
		changes []*Change
		found   conflicts
		records = map[string]*FileRecord{}
	)

	for _, item := range items {
		if _, ok := byFile[item.File]; !ok {
			order = append(order, item.File)
		}

		byFile[item.File] = append(byFile[item.File], item)
	}

	for _, path := range order {
		var old *FileRecord
		if previous != nil {
			old = previous.Files[path]
		}

		change, record, err := planFile(path, old, byFile[path], force, &found)
		if err != nil {
			return nil, nil, err
		}

		records[path] = record

		if change != nil {
			changes = append(changes, change)
		}
	}

	// Files of the previous install that hep no longer writes.
	if previous != nil {
		for path, old := range previous.Files {
			if _, ok := byFile[path]; ok {
				continue
			}

			change, err := planRemoval(path, old, force, &found)
			if err != nil {
				return nil, nil, err
			}

			if change != nil {
				changes = append(changes, change)
			}
		}
	}

	if err := found.err("install"); err != nil {
		return nil, nil, err
	}

	return changes, records, nil
}

func planFile(path string, old *FileRecord, items []Item, force bool, found *conflicts) (*Change, *FileRecord, error) {
	content, exists, mode, err := readFile(path)
	if err != nil {
		return nil, nil, err
	}

	record := &FileRecord{Existed: exists, Mode: mode}
	if old != nil {
		record.Existed, record.Backup, record.CreatedDirs, record.Mode = old.Existed, old.Backup, old.CreatedDirs, old.Mode
		record.Written, record.Pristine = old.Written, old.Pristine
	}

	if !exists {
		mode = items[0].Mode
		if mode == 0 {
			mode = 0o600
		}
	}

	if record.Mode == 0 {
		record.Mode = mode
	}

	previous := map[string]ValueRecord{}

	if old != nil {
		for _, value := range old.Values {
			previous[value.key()] = value
		}
	}

	after := content
	secret := false

	for _, item := range items {
		value := item.record()
		secret = secret || item.Secret

		current, present, err := getValue(value, after)
		if err != nil {
			return nil, nil, layoutError(path, err)
		}

		if prior, ok := previous[value.key()]; ok {
			value.Previous, value.Prune = prior.Previous, prior.Prune
			if (!present || digest(current) != prior.Hash) && !force {
				*found = append(*found, describe(path, value)+" (edited)")
			}

			delete(previous, value.key())
		} else {
			if present && item.Secret && !force {
				if desired, err := canonical(value, item.Value); err != nil || !bytes.Equal(desired, current) {
					*found = append(*found, describe(path, value)+" (holds another credential)")
				}
			}

			if present && !item.Secret {
				text := string(current)
				value.Previous = &text
			}

			if value.Prune, err = parentMissing(value, content); err != nil {
				return nil, nil, layoutError(path, err)
			}
		}

		if after, err = setValue(value, after, item.Value); err != nil {
			return nil, nil, layoutError(path, err)
		}

		written, _, err := getValue(value, after)
		if err != nil {
			return nil, nil, layoutError(path, err)
		}

		value.Hash = digest(written)
		record.Values = append(record.Values, value)
	}

	// Values hep managed before but no longer writes go back to what they were.
	for _, stale := range previous {
		var err error
		if after, err = restoreValue(path, stale, after, force, found); err != nil {
			return nil, nil, err
		}
	}

	if exists && bytes.Equal(after, content) {
		return nil, record, nil
	}

	return &Change{
		record: record, Path: path, Before: content, After: after, Mode: mode, Existed: exists, Secret: secret,
	}, record, nil
}

// canonical is the canonical form of value as hep would write it.
func canonical(value ValueRecord, raw []byte) ([]byte, error) {
	if value.Kind == KindFile {
		return raw, nil
	}

	var empty []byte

	written, err := setValue(value, empty, raw)
	if err != nil {
		return nil, err
	}

	current, _, err := getValue(value, written)

	return current, err
}

// restoreValue puts back what value replaced, unless a person changed it
// since (then it is a conflict, or with force restored anyway).
func restoreValue(path string, value ValueRecord, content []byte, force bool, found *conflicts) ([]byte, error) {
	current, present, err := getValue(value, content)
	if err != nil {
		return nil, layoutError(path, err)
	}

	if !present {
		return content, nil
	}

	if digest(current) != value.Hash && !force {
		*found = append(*found, describe(path, value)+" (edited)")

		return content, nil
	}

	if value.Previous != nil {
		content, err = setValue(value, content, []byte(*value.Previous))
	} else {
		content, err = deleteValue(value, content)
	}

	if err != nil {
		return nil, layoutError(path, err)
	}

	return content, nil
}

// planUninstall computes the changes that remove an install.
func planUninstall(install *Install, force bool) ([]*Change, error) {
	var (
		changes []*Change
		found   conflicts
	)

	for _, path := range sortedFiles(install) {
		change, err := planRemoval(path, install.Files[path], force, &found)
		if err != nil {
			return nil, err
		}

		if change != nil {
			changes = append(changes, change)
		}
	}

	if err := found.err("uninstall"); err != nil {
		return nil, err
	}

	return changes, nil
}

// planRemoval restores one file. A file still exactly as hep last wrote it
// gets its backup back byte for byte (or is removed when hep created it);
// otherwise each managed value is restored on its own.
func planRemoval(path string, record *FileRecord, force bool, found *conflicts) (*Change, error) {
	content, exists, mode, err := readFile(path)
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, nil
	}

	secret := false
	for _, value := range record.Values {
		secret = secret || value.Secret
	}

	change := &Change{record: record, Path: path, Before: content, Mode: mode, Existed: true, Secret: secret}

	if record.Pristine && digest(content) == record.Written {
		if !record.Existed {
			change.Delete = true

			return change, nil
		}

		if record.Backup != "" {
			backup, ok, _, err := readFile(record.Backup)
			if err != nil {
				return nil, err
			}

			if ok {
				change.After, change.Restore = backup, record.Backup

				return change, nil
			}
		}
	}

	after := content
	for _, value := range record.Values {
		if after, err = restoreValue(path, value, after, force, found); err != nil {
			return nil, err
		}
	}

	if !record.Existed && emptyDocument(after) {
		change.Delete = true

		return change, nil
	}

	if bytes.Equal(after, content) {
		return nil, nil
	}

	change.After = after

	return change, nil
}

func emptyDocument(content []byte) bool {
	trimmed := strings.TrimSpace(string(content))

	return trimmed == "" || trimmed == "{}"
}

func sortedFiles(install *Install) []string {
	paths := make([]string, 0, len(install.Files))
	for path := range install.Files {
		paths = append(paths, path)
	}

	sort.Strings(paths)

	return paths
}

// apply writes changes. Before hep's first change to an existing file it
// keeps a backup next to it (`<file>.hep-backup-<UTC time>`, same mode).
func apply(changes []*Change, now time.Time) error {
	for _, change := range changes {
		if err := applyOne(change, now); err != nil {
			return fmt.Errorf("%s: %w", change.Path, err)
		}
	}

	return nil
}

func applyOne(change *Change, now time.Time) error {
	record := change.record

	if change.Delete {
		if err := os.Remove(change.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		removeEmptyDirs(record.CreatedDirs)

		return nil
	}

	if change.Existed && record.Backup == "" && change.Restore == "" {
		record.Backup = change.Path + ".hep-backup-" + now.UTC().Format("20060102T150405Z")
		if err := writeFile(record.Backup, change.Before, change.Mode); err != nil {
			return fmt.Errorf("back up: %w", err)
		}
	}

	if !change.Existed {
		created, err := makeDirs(filepath.Dir(change.Path))
		if err != nil {
			return err
		}

		if len(record.CreatedDirs) == 0 {
			record.CreatedDirs = created
		}
	}

	if err := writeFile(change.Path, change.After, change.Mode); err != nil {
		return err
	}

	// The backup restores the file byte for byte only while nobody else
	// changed it between hep's writes.
	if record.Written == "" {
		record.Pristine = true
	} else {
		record.Pristine = record.Pristine && digest(change.Before) == record.Written
	}

	record.Written = digest(change.After)

	if change.Restore != "" {
		if err := os.Remove(change.Restore); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	return nil
}
