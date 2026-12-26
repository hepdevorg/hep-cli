package gateway

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/credentials"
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
	// release ends hep's management of the file (its record goes once
	// written).
	release bool
	// backup keeps a copy of a file hep never managed, which a release
	// changes.
	backup bool
	// id is the file as planned: apply refuses one that changed since.
	id fileID
	// values are the managed values the change touches; a diff shows only
	// those.
	values []ValueRecord
	// backupInfo is the backup a byte-for-byte restore read; it is removed
	// afterwards only while it is still that file with those bytes.
	backupInfo fs.FileInfo
	// journal is the path the file's record is under when it is another
	// path to the same file (a re-run through a symlink); the record moves
	// to Path once the write settles.
	journal string
}

// planned is the changes of one install or uninstall of one harness.
type planned struct {
	records map[string]*FileRecord
	changes []*Change
	// kept are backups left in place: their files are not restored byte for
	// byte.
	kept []KeptBackup
	// notes say what else the changes leave.
	notes []string
}

func (p *planned) add(change *Change) {
	if change != nil {
		p.changes = append(p.changes, change)
	}
}

// ChangedError is a plan refused because a person changed what hep wrote.
type ChangedError struct {
	action string
	values []string
}

func (e *ChangedError) Error() string {
	return e.What() + "\nre-run with --force to " + e.action + " anyway"
}

// What names what was changed, for a command without --force.
func (e *ChangedError) What() string {
	return e.action + " would overwrite changes made since hep wrote them:\n  " + strings.Join(e.values, "\n  ")
}

// ClaimedError is a plan refused because Env's install manages the settings.
type ClaimedError struct {
	Env   string
	label string
	found []string
}

func (e *ClaimedError) Error() string {
	return e.label + " would take over settings another install manages:\n  " + strings.Join(e.found, "\n  ") +
		"\nuninstall that one first (--force does not override this)"
}

// conflicts collects managed values a person changed.
type conflicts []string

func (c conflicts) err(action string) error {
	if len(c) == 0 {
		return nil
	}

	return exit.With(exit.Conflict, &ChangedError{action: action, values: c})
}

func layoutError(path string, err error) error {
	if errors.Is(err, edit.ErrLayout) {
		return exit.With(exit.Blocked, fmt.Errorf(
			"%s has the settings hep changes in a layout it cannot edit safely (%w); move or remove them by hand",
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
func planInstall(previous *Install, items []Item, force bool) (*planned, error) {
	return planInstallKeeping(previous, items, force, nil)
}

// planInstallKeeping is planInstall where the previous values that items do
// not name and keep reports stay exactly as they are: neither restored nor
// checked for edits.
func planInstallKeeping(previous *Install, items []Item, force bool, keep func(ValueRecord) bool) (*planned, error) {
	var (
		order  []string
		byFile = map[string][]Item{}
		found  conflicts
		out    = &planned{records: map[string]*FileRecord{}}
	)

	for _, item := range items {
		if _, ok := byFile[item.File]; !ok {
			order = append(order, item.File)
		}

		byFile[item.File] = append(byFile[item.File], item)
	}

	// A previous record is the same file when its path or its resolved
	// target matches, so a path that now reaches it through another symlink
	// keeps its record rather than restoring it.
	matched := map[string]bool{}

	for _, path := range order {
		old, oldPath, err := previousRecord(previous, path)
		if err != nil {
			return nil, err
		}

		matched[oldPath] = true

		change, record, err := planFile(path, old, byFile[path], force, &found, keep)
		if err != nil {
			return nil, err
		}

		if change != nil && oldPath != "" && oldPath != path {
			change.journal = oldPath
		}

		out.records[path] = record
		out.add(change)
	}

	// Files of the previous install that hep no longer writes.
	if previous != nil {
		for _, path := range sortedFiles(previous) {
			if matched[path] {
				continue
			}

			if old := previous.Files[path]; keep != nil && slices.ContainsFunc(old.Values, keep) {
				change, record, err := planFile(path, old, nil, force, &found, keep)
				if err != nil {
					return nil, err
				}

				out.records[path] = record
				out.add(change)

				continue
			}

			if err := planRemoval(path, previous.Files[path], force, &found, out); err != nil {
				return nil, err
			}
		}
	}

	if err := found.err("install"); err != nil {
		return nil, err
	}

	return out, nil
}

// previousRecord is previous's record of the file path names, by path or by
// resolved target, and the path it is recorded under ("" when none).
func previousRecord(previous *Install, path string) (*FileRecord, string, error) {
	if previous == nil {
		return nil, "", nil
	}

	if old := previous.Files[path]; old != nil {
		return old, path, nil
	}

	target, err := resolve(path)
	if err != nil {
		return nil, "", err
	}

	for _, other := range sortedFiles(previous) {
		record := previous.Files[other]
		if record.Target == target {
			return record, other, nil
		}

		if resolved, err := resolve(other); err == nil && resolved == target {
			return record, other, nil
		}
	}

	return nil, "", nil
}

func planFile(
	path string,
	old *FileRecord,
	items []Item,
	force bool,
	found *conflicts,
	keep func(ValueRecord) bool,
) (*Change, *FileRecord, error) {
	// A credential file must stay private even when hep leaves it as it is.
	for _, item := range items {
		if item.Secret {
			if err := privateFileError(path); err != nil {
				return nil, nil, err
			}

			break
		}
	}

	id, err := identify(path)
	if err != nil {
		return nil, nil, err
	}

	if err = movedTarget(path, old, id.target); err != nil {
		return nil, nil, err
	}

	content, exists, mode, err := readFile(path)
	if err != nil {
		return nil, nil, err
	}

	record := &FileRecord{Existed: exists, Mode: mode}
	if old != nil {
		record.Existed, record.Backup, record.CreatedDirs, record.Mode = old.Existed, old.Backup, old.CreatedDirs, old.Mode
		record.Written, record.Pristine, record.BackupHash = old.Written, old.Pristine, old.BackupHash
	}

	record.Target = id.target

	if !exists {
		mode = 0o600
		if len(items) > 0 && items[0].Mode != 0 {
			mode = items[0].Mode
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

	// Values hep managed before but no longer writes go back to what they
	// were first, so the new values apply to (and remember) what is there
	// without them: a whole file hep wrote becomes the keys it now manages
	// in that file, or the other way round, without taking hep's old values
	// for a person's.
	wanted := make(map[string]bool, len(items))
	for _, item := range items {
		wanted[item.record().key()] = true
	}

	after := content

	var stale, kept []ValueRecord

	for _, key := range slices.Sorted(maps.Keys(previous)) {
		if wanted[key] {
			continue
		}

		if keep != nil && keep(previous[key]) {
			kept = append(kept, previous[key])

			continue
		}

		if after, err = restoreValue(path, previous[key], after, force, found); err != nil {
			return nil, nil, err
		}

		stale = append(stale, previous[key])
	}

	base := after
	secret := false

	for _, item := range items {
		value := item.record()
		secret = secret || item.Secret

		current, present, err := getValue(value, after)
		if err != nil {
			return nil, nil, layoutError(path, err)
		}

		prior, managed := previous[value.key()]
		if value.yields() && present && (!managed || digest(current) != prior.Hash) {
			continue
		}

		if managed {
			value.Previous, value.Prune = prior.Previous, prior.Prune
			if (!present || digest(current) != prior.Hash) && !force && !value.yields() &&
				!movedMarketplace(path, prior, after) {
				// An edit to what hep writes now overwrites nothing.
				desired, err := canonical(value, item.Value)
				if !present || err != nil || !bytes.Equal(desired, current) {
					*found = append(*found, describe(path, value)+" (edited)")
				}
			}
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

			if value.Prune, err = parentMissing(value, base); err != nil {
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

	// One order whichever values were kept, so a re-run records the same.
	record.Values = append(record.Values, kept...)
	slices.SortStableFunc(record.Values, func(a, b ValueRecord) int { return strings.Compare(a.key(), b.key()) })
	values := slices.Concat(record.Values, stale)

	// Nothing to write, or only kept values of a file that is gone.
	if bytes.Equal(after, content) && (exists || len(items) == 0) {
		return nil, record, nil
	}

	return &Change{
		record: record, Path: path, Before: content, After: after, Mode: mode, Existed: exists, Secret: secret,
		id: id, values: values,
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
// since (then it is a conflict, or with force restored anyway). A value that
// yields stays where it was changed or hep cannot edit the file.
func restoreValue(path string, value ValueRecord, content []byte, force bool, found *conflicts) ([]byte, error) {
	current, present, err := getValue(value, content)

	switch {
	case value.yields() && (err != nil || present && digest(current) != value.Hash):
		return content, nil //nolint:nilerr // A yielding value hep cannot read stays.
	case err != nil:
		return nil, layoutError(path, err)
	}

	if !present {
		// Gone is fine when there was nothing before hep; otherwise the
		// person removed a value hep would restore.
		if value.Previous == nil {
			return content, nil
		}

		if !force && !movedMarketplace(path, value, content) {
			*found = append(*found, describe(path, value)+" (removed)")

			return content, nil
		}
	} else if digest(current) != value.Hash && !force && !movedMarketplace(path, value, content) {
		*found = append(*found, describe(path, value)+" (edited)")

		return content, nil
	}

	var restored []byte

	if value.Previous != nil {
		if restored, err = setValue(value, content, []byte(*value.Previous)); err == nil {
			restored, err = currentMarketplace(path, restored)
		}
	} else {
		restored, err = deleteValue(value, content)
	}

	switch {
	case err != nil && value.yields():
		return content, nil
	case err != nil:
		return nil, layoutError(path, err)
	}

	return restored, nil
}

// planUninstall computes the changes that remove an install.
func planUninstall(install *Install, force bool) (*planned, error) {
	var found conflicts

	out := &planned{}

	for _, path := range sortedFiles(install) {
		if err := planRemoval(path, install.Files[path], force, &found, out); err != nil {
			return nil, err
		}
	}

	if err := found.err("uninstall"); err != nil {
		return nil, err
	}

	return out, nil
}

// planRemoval plans the end of hep's management of one file. A file still
// exactly as hep last wrote it gets its backup back byte for byte (or is
// removed when hep created it); a file that existed before hep and is gone
// is drift, recreated from its backup with force; otherwise each managed
// value is restored on its own and the backup is kept.
func planRemoval(path string, record *FileRecord, force bool, found *conflicts, out *planned) error {
	change, err := removal(path, record, force, found)
	if err != nil {
		return err
	}

	out.add(change)

	if record.Backup == "" || (change != nil && change.Restore != "") {
		return nil
	}

	if _, err = os.Lstat(record.Backup); err == nil {
		out.kept = append(out.kept, KeptBackup{File: path, Backup: record.Backup})
	}

	return nil
}

// handOver settles the backup of record, whose install is gone, while another
// install still manages the file: the oldest backup, which shows the file before
// all of them, stays with one of those, and the other, which holds hep's own
// values, goes. It reports whether there is such an install.
func (m *Manifest) handOver(path string, record FileRecord) bool {
	var other *FileRecord

	for _, install := range m.Installs {
		if file := install.Files[path]; file != nil && !file.Existed {
			// hep created the file, so the backup holds only what came after.
			m.orphans = append(m.orphans, orphan{file: path, path: record.Backup, hash: record.BackupHash})

			return true
		}

		// A backup's name ends in when hep took it.
		if file := install.Files[path]; file != nil && file.Backup != "" &&
			(other == nil || file.Backup < other.Backup) {
			other = file
		}
	}

	if other == nil {
		return false
	}

	if other.Backup > record.Backup {
		// What the person changed in between is in the file alone.
		record.Backup, other.Backup = other.Backup, record.Backup
		record.BackupHash, other.BackupHash, other.Pristine = other.BackupHash, record.BackupHash, false
	}

	m.orphans = append(m.orphans, orphan{file: path, path: record.Backup, hash: record.BackupHash})

	return true
}

// passOn gives what hep created in the file at path, for an install that no
// longer has it (gone, by its old record), to the installs that still manage
// the file: the last one removes the objects and arrays, and the file, once
// they are empty. left is the install's present record; nil for none.
func (m *Manifest) passOn(path string, gone FileRecord, left *FileRecord) {
	created := func(v ValueRecord) bool {
		return v.Prune &&
			(left == nil || !slices.ContainsFunc(left.Values, func(o ValueRecord) bool { return o.key() == v.key() }))
	}

	for _, install := range m.Installs {
		file := install.Files[path]
		if file == nil || file == left {
			continue
		}

		for i, value := range file.Values {
			file.Values[i].Prune = value.Prune || slices.ContainsFunc(gone.Values, func(v ValueRecord) bool {
				return created(v) && slices.Equal(v.parent(), value.parent())
			})
		}

		if gone.Existed || left != nil || !file.Existed {
			continue
		}

		// A backup that was taken since holds hep's own values.
		if file.Backup != "" {
			m.orphans = append(m.orphans, orphan{file: path, path: file.Backup, hash: file.BackupHash})
		}

		file.Existed, file.Pristine, file.Backup, file.BackupHash = false, false, "", ""
	}
}

// records copies install's file records, which applying changes replaces.
func (i *Install) records() map[string]FileRecord {
	copied := make(map[string]FileRecord, len(i.Files))
	for path, record := range i.Files {
		copied[path] = *record
	}

	return copied
}

// movedTarget refuses a path that now names another file than the one hep
// changed: changing either, or binding the other's backup to it, could lose
// someone's configuration. --force does not override it.
func movedTarget(path string, record *FileRecord, target string) error {
	if record == nil || record.Target == "" || record.Target == target {
		return nil
	}

	message := fmt.Sprintf("%s now resolves to %s, not to %s, which hep changed; nothing was changed", path,
		target, record.Target)
	if record.Backup != "" {
		message += " and its backup " + record.Backup + " stays"
	}

	return exit.New(exit.Conflict, message+". Point the path back, or restore the file by hand")
}

func removal(path string, record *FileRecord, force bool, found *conflicts) (*Change, error) {
	id, err := identify(path)
	if err != nil {
		return nil, err
	}

	if err = movedTarget(path, record, id.target); err != nil {
		return nil, err
	}

	content, exists, mode, err := readFile(path)
	if err != nil {
		return nil, err
	}

	secret := false
	for _, value := range record.Values {
		secret = secret || value.Secret
	}

	change := &Change{
		record: record, Path: path, Before: content, Mode: mode, Existed: exists, Secret: secret, release: true,
		id: id, values: record.Values,
	}

	var (
		backup     []byte
		backupInfo fs.FileInfo
	)

	if record.Existed && record.Backup != "" && (!exists || (record.Pristine && digest(content) == record.Written)) {
		backup, backupInfo, err = readBackup(record.Backup, record.BackupHash)
		if errors.Is(err, errBackupChanged) {
			return nil, exit.New(exit.Conflict, record.Backup+" is no longer the backup hep took (it changed, or "+
				"is not a regular file); nothing was changed. Restore "+path+" from it by hand, or remove it to "+
				"restore hep's values one by one")
		}

		if err != nil {
			return nil, err
		}
	}

	if backup, err = currentMarketplace(path, backup); err != nil {
		return nil, err
	}

	hasBackup := backupInfo != nil
	change.backupInfo = backupInfo

	if !exists {
		if !hasBackup || record.yields() && !force {
			return nil, nil
		}

		if !force {
			*found = append(*found, path+" (removed; --force recreates it from "+record.Backup+")")

			return nil, nil
		}

		change.After, change.Restore, change.Mode = backup, record.Backup, record.Mode

		return change, nil
	}

	if record.Pristine && digest(content) == record.Written {
		if !record.Existed {
			change.Delete = true

			return change, nil
		}

		if hasBackup {
			change.After, change.Restore = backup, record.Backup

			return change, nil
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

	change.After = after

	// Restored value by value, the file can still be all it was before hep.
	if record.Backup != "" {
		backup, info, err := readBackup(record.Backup, record.BackupHash)
		if err == nil && info != nil {
			if backup, err = currentMarketplace(path, backup); err == nil && bytes.Equal(after, backup) {
				change.Restore, change.backupInfo = record.Backup, info

				return change, nil
			}
		}
	}

	if bytes.Equal(after, content) {
		return nil, nil
	}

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

// errStale is a file that changed between planning and writing.
var errStale = exit.New(exit.Conflict, "changed after hep read it; nothing was written to it. Re-run the command")

// applyChanges writes changes one file at a time. Before each write the
// manifest records it as pending, with the backup it takes, so a failure at
// any point leaves a manifest the next load settles: hep's values are never
// taken for a person's, and no backup is left unrecorded.
func (m *Manifest) applyChanges(dir string, install *Install, changes []*Change, now time.Time) error {
	for _, change := range changes {
		if err := m.applyChange(dir, install, change, now); err != nil {
			return fmt.Errorf("%s: %w", change.Path, err)
		}
	}

	return nil
}

func (m *Manifest) applyChange(dir string, install *Install, change *Change, now time.Time) error {
	record := change.record
	pending := &Pending{
		From: fileHash(change.Before, change.Existed), To: fileHash(change.After, !change.Delete),
		Target: change.id.target,
	}

	if change.release {
		// Only a byte-for-byte restore makes the backup redundant; otherwise
		// it stays (planRemoval reports it as kept).
		pending.Removes = change.Restore

		if change.backup {
			backup, err := backupName(dir, change.Path, now)
			if err != nil {
				return err
			}

			pending.Creates = backup
		}
	} else {
		// Only a person's file is backed up, once, and never a secret: a new
		// file hep creates (O_EXCL), whose hash uninstall checks.
		if record.Existed && record.Backup == "" && change.Existed && !change.Secret {
			backup, err := backupName(dir, change.Path, now)
			if err != nil {
				return err
			}

			record.Backup, record.BackupHash, pending.Creates = backup, digest(change.Before), backup
		}

		if !change.Existed && len(record.CreatedDirs) == 0 {
			missing, err := missingDirs(filepath.Dir(change.Path))
			if err != nil {
				return err
			}

			if len(missing) == 0 {
				missing = m.createdFor(filepath.Dir(change.Path))
			}

			record.CreatedDirs = missing
		}

		// The backup restores the file byte for byte only while nobody else
		// changed it between hep's writes.
		record.Pristine = record.Written == "" || (record.Pristine && pending.From == record.Written)
		record.Written = pending.To
		pending.Next = record
	}

	// The pending write goes on the file's existing record, so there is one
	// record per file even before the write settles.
	key := change.Path
	if change.journal != "" {
		key, pending.Moves = change.journal, change.Path
	}

	current := install.Files[key]
	if current == nil {
		current = &FileRecord{Existed: change.Existed}
		install.Files[key] = current
	}

	current.Pending = pending

	if err := m.save(dir); err != nil {
		return err
	}

	created, err := applyOne(change, pending.Creates)

	switch {
	case err == nil:
	case errors.Is(err, errNotDurable):
		// A write that landed but may not be durable stays pending: the next
		// load settles it from the file.
		return err
	case errors.Is(err, errLockRelease):
		// The write landed; only the harness's lock is left behind. It
		// counts as written, and the command reports the lock at the end.
		m.unreleased = append(m.unreleased, fmt.Errorf("%s: %w", change.Path, err))
	default:
		// Anything else failed before the file changed.
		m.abandon(install, key, created)

		return errors.Join(err, m.save(dir))
	}

	m.adopt(install, key, pending)

	if change.backup {
		m.spared = append(m.spared, KeptBackup{File: change.Path, Backup: pending.Creates})
	}

	if pending.Removes != "" {
		m.orphans = append(m.orphans, orphan{
			file: change.Path, path: pending.Removes, hash: record.BackupHash, info: change.backupInfo,
		})
	}

	return nil
}

// createdFor is the directories hep created for another file, of any install,
// down to dir, outermost first, when dir is one of them: each file hep
// creates there then removes them once the directory is empty, whichever of
// them goes last.
func (m *Manifest) createdFor(dir string) []string {
	for _, key := range m.sortedKeys() {
		install := m.Installs[key]

		for _, path := range sortedFiles(install) {
			dirs := install.Files[path].CreatedDirs
			if i := slices.Index(dirs, dir); i >= 0 {
				return slices.Clone(dirs[:i+1])
			}
		}
	}

	return nil
}

// applyOne writes one file once it is still exactly as planned (the same
// target, file, mode and bytes), after taking backup (when not empty), and
// reports whether it created the backup. An error wrapping errLockRelease
// is a write that landed.
func applyOne(change *Change, backup string) (created bool, err error) {
	// A harness's lock sits next to its file, so a new file's directories
	// come first (recorded in the plan as created); a write that does not
	// land prunes them once the lock is gone.
	var made []string

	if !change.Existed {
		if made, err = makeDirs(filepath.Dir(change.Path)); err != nil {
			removeEmptyDirs(made)

			return false, err
		}
	}

	// The re-read and the write happen under the harness's own lock, so a
	// harness that writes the file concurrently cannot be overwritten.
	lock, err := lockHarness(change.Path)
	if err != nil {
		removeEmptyDirs(made)

		return false, err
	}

	created, err = writeChange(change, backup, lock)
	releaseErr := lock.release()

	switch {
	case errors.Is(err, errNotDurable):
		return created, errors.Join(err, releaseErr)
	case err != nil:
		removeEmptyDirs(made)

		if releaseErr != nil {
			// Nothing landed, so the release failure must not read as a
			// landed write.
			err = errors.Join(err, errors.New(releaseErr.Error()))
		}

		return created, err
	}

	if change.Delete {
		removeEmptyDirs(change.record.CreatedDirs)
	}

	return created, releaseErr
}

// writeChange is applyOne's write, under the harness's lock (nil when the
// file has none).
func writeChange(change *Change, backup string, lock *harnessLock) (created bool, err error) {
	// Everything the plan relied on is checked under the lock.
	if err = change.unchanged(); err != nil {
		return false, err
	}

	if change.Delete {
		if err = lock.check(); err != nil {
			return false, err
		}

		return false, removeFile(change.Path)
	}

	// A failed backup leaves no file of hep's: writeBackup creates its file
	// exclusively and removes it on failure.
	if backup != "" {
		if err = writeBackup(backup, change.Before); err != nil {
			return false, fmt.Errorf("back up: %w", err)
		}

		created = true
	}

	if change.Secret {
		if err = lock.check(); err != nil {
			return created, err
		}

		// A file in place whose directory did not sync is written; it counts
		// once hep's own sync of the directory succeeds.
		err = credentials.WritePrivateFile(change.Path, change.After)
		if err != nil && !errors.Is(err, credentials.ErrNotDurable) {
			return created, err
		}

		return created, notDurable(syncDir(filepath.Dir(change.Path)))
	}

	// The lock stays fresh through the temporary file's write and sync, and
	// is checked once more right before the rename makes the write visible.
	return created, writeFile(change.Path, change.After, change.Mode, lock.check)
}

// unchanged refuses a change whose file is no longer as planned: its
// target, identity, mode or bytes.
func (c *Change) unchanged() error {
	id, err := identify(c.Path)
	if err != nil {
		return err
	}

	if !id.same(c.id) {
		return errStale
	}

	current, exists, _, err := readFile(c.Path)
	if err != nil {
		return err
	}

	if exists != c.Existed || !bytes.Equal(current, c.Before) {
		return errStale
	}

	return nil
}

// Unchanged refuses the plan when a file it changes is no longer as
// planned, as applying it would; nothing is written.
func (p *HarnessPlan) Unchanged() error {
	for _, change := range p.Changes {
		if err := change.unchanged(); err != nil {
			return fmt.Errorf("%s %w", change.Path, err)
		}
	}

	return nil
}

// claimed lists the values of items another install (another environment's)
// already manages: taking them over would leave two installs restoring the
// same setting. Files compare by their resolved targets, so paths that alias
// one file through symlinks are one file.
func claimed(manifest *Manifest, key string, items []Item) (found []string, env string, err error) {
	targets := make(map[string]string, len(items))

	for _, it := range items {
		if _, ok := targets[it.File]; ok {
			continue
		}

		target, err := resolve(it.File)
		if err != nil {
			return nil, "", err
		}

		targets[it.File] = target
	}

	for _, other := range manifest.sortedKeys() {
		install := manifest.Installs[other]
		if other == key {
			continue
		}

		for _, path := range sortedFiles(install) {
			record := install.Files[path]
			theirs := map[string]bool{path: true, record.Target: true}

			if target, err := resolve(path); err == nil {
				theirs[target] = true
			}

			for _, it := range items {
				if !theirs[it.File] && !theirs[targets[it.File]] {
					continue
				}

				want := it.record().key()

				for _, value := range record.Values {
					if value.key() == want {
						env = install.Env
						found = append(found, fmt.Sprintf("%s (installed by `hep install --env %s %s`)",
							describe(it.File, value), install.Env,
							TargetArgs(install.Harness, install.HarnessProfile)))
					}
				}
			}
		}
	}

	return found, env, nil
}

// TargetArgs are the flags that name harness id in profile (empty: none).
func TargetArgs(id, profile string) string {
	if profile == "" {
		return "--harness " + id
	}

	return "--harness " + id + " --omp-profile " + profile
}
