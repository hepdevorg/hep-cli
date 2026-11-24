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
	"syscall"
	"time"

	"github.com/bytedance/sonic"
	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// manifestVersion is the manifest's schema version.
const manifestVersion = 1

// Manifest records everything hep gateway install wrote, so a re-run changes
// only what differs, a person's edit is never overwritten silently, and
// uninstall restores what was there before. A secret value is recorded only
// by its hash; a Previous value can still hold a person's own credential, so
// the manifest is mode 0600 in a private 0700 directory.
type Manifest struct {
	// Installs is keyed by "<env>/<harness>".
	Installs map[string]*Install `json:"installs"`
	// disk is the manifest as last read or written; an unchanged manifest is
	// not rewritten.
	disk []byte
	// orphans are backups of writes that never landed, or of files hep no
	// longer manages; they are removed once the manifest no longer names
	// them.
	orphans []string
	Version int `json:"version"`
}

// Install is one harness installed for one environment.
type Install struct {
	InstalledAt time.Time              `json:"installed_at"`
	Files       map[string]*FileRecord `json:"files"`
	Harness     string                 `json:"harness"`
	Env         string                 `json:"env"`
	Auth        string                 `json:"auth"`
	Scope       string                 `json:"scope,omitempty"`
	HepVersion  string                 `json:"hep_version"`
	// HarnessVersion is the harness version detected at install.
	HarnessVersion string `json:"harness_version,omitempty"`
}

// FileRecord is one file hep changed.
type FileRecord struct {
	// Pending is a write hep started and may not have finished.
	Pending *Pending `json:"pending,omitempty"`
	// Backup is the copy of the file taken before hep's first change; empty
	// when the file did not exist, and never taken of a secret file.
	Backup string `json:"backup,omitempty"`
	// Target is the file the path resolved to (through symlinks) when hep
	// last planned it; installs of other environments compare targets.
	Target string `json:"target,omitempty"`
	// Written is the hash of the whole file after hep's last write. When the
	// file still has it, uninstall restores the backup byte for byte.
	Written string `json:"written"`
	// CreatedDirs are the directories hep created for the file, outermost
	// first; uninstall removes them when empty.
	CreatedDirs []string      `json:"created_dirs,omitempty"`
	Values      []ValueRecord `json:"values"`
	Mode        fs.FileMode   `json:"mode"`
	// Existed is whether the file existed before hep's first change.
	Existed bool `json:"existed"`
	// Pristine is whether the file changed only through hep since the backup
	// (or since hep created it), so restoring the backup loses nothing.
	Pristine bool `json:"pristine"`
}

// Pending is recorded before hep writes a file, so an error or a crash
// between that write and the next manifest save never loses what hep wrote
// or what was there before: the next load compares the file with From and To.
type Pending struct {
	// Next is the record once the write landed; nil when the write ends hep's
	// management of the file.
	Next *FileRecord `json:"next,omitempty"`
	// From and To are the file's hashes before and after the write; empty is
	// no file.
	From string `json:"from"`
	To   string `json:"to"`
	// Creates is the backup this write takes; it goes if the write did not
	// land.
	Creates string `json:"creates,omitempty"`
	// Removes is the backup that goes once the write landed.
	Removes string `json:"removes,omitempty"`
}

// ValueRecord is one value hep manages in a file.
type ValueRecord struct {
	// Previous is the value before hep's first change (canonical JSON), nil
	// when there was none. Never set for secrets.
	Previous *string `json:"previous,omitempty"`
	Kind     Kind    `json:"kind"`
	// Hash is the hash of the canonical value hep wrote.
	Hash string   `json:"hash"`
	Path []string `json:"path"`
	// Prune removes parents left empty on removal (hep created them).
	Prune  bool `json:"prune,omitempty"`
	Secret bool `json:"secret,omitempty"`
}

// key names a value within its file.
func (v ValueRecord) key() string { return string(v.Kind) + ":" + fmt.Sprintf("%q", v.Path) }

func installKey(env, harness string) string { return env + "/" + harness }

// manifestDir is ~/.config/hep/gateway.
func manifestDir(dir string) string { return filepath.Join(dir, "gateway") }

// manifestPath is ~/.config/hep/gateway/install.json.
func manifestPath(dir string) string { return filepath.Join(manifestDir(dir), "install.json") }

// lockPath is the lock every command that changes harness files holds.
func lockPath(dir string) string { return filepath.Join(manifestDir(dir), "install.lock") }

// lockWait bounds how long a command waits for another one to finish.
const lockWait = 30 * time.Second

// lock takes the exclusive lock on hep's gateway directory, waiting up to
// lockWait for another hep process to release it.
func lock(dir string) (*os.File, error) {
	if err := privateManifestDir(dir); err != nil {
		return nil, err
	}

	path := lockPath(dir)

	//nolint:gosec // G304: hep's own lock file under its private configuration directory.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}

	retry := time.NewTicker(50 * time.Millisecond)
	defer retry.Stop()

	timeout := time.NewTimer(lockWait)
	defer timeout.Stop()

	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return file, nil
		}

		if !errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.Join(err, file.Close())
		}

		select {
		case <-retry.C:
		case <-timeout.C:
			return nil, errors.Join(exit.New(exit.Blocked,
				"another hep gateway command is changing harness configuration ("+path+"); re-run once it finishes"),
				file.Close())
		}
	}
}

// unlock releases the lock by closing its file.
func unlock(file *os.File) {
	//nolint:errcheck,gosec // Closing releases the lock even when it reports an error; nothing is left to undo.
	file.Close()
}

// privateManifestDir creates hep's gateway directory and keeps it a real
// directory owned by this user with no group or other access, and the
// manifest mode 0600.
func privateManifestDir(dir string) error {
	path := manifestDir(dir)
	if _, err := makeDirs(path); err != nil {
		return err
	}

	info, err := os.Lstat(path)
	if err != nil {
		return err
	}

	if !info.IsDir() || !ownedByMe(info) {
		return exit.New(exit.Blocked, path+" must be a real directory owned by you")
	}

	if info.Mode().Perm()&0o077 != 0 {
		if err = os.Chmod(path, info.Mode().Perm()&0o700); err != nil {
			return err
		}
	}

	manifest := manifestPath(dir)

	info, err = os.Lstat(manifest)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() || !ownedByMe(info) {
		return exit.New(exit.Blocked, manifest+" must be a regular file owned by you")
	}

	if info.Mode().Perm()&0o077 != 0 {
		return os.Chmod(manifest, info.Mode().Perm()&0o600)
	}

	return nil
}

func ownedByMe(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && int(stat.Uid) == os.Getuid()
}

// loadManifest reads the manifest under hep's config dir (a missing one is
// empty) and settles the writes it records as pending.
func loadManifest(dir string) (*Manifest, error) {
	path := manifestPath(dir)

	body, exists, _, err := readFile(path)
	if err != nil {
		return nil, err
	}

	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{}, disk: body}
	if !exists {
		return manifest, nil
	}

	if err = sonic.Unmarshal(body, manifest); err != nil {
		return nil, fmt.Errorf("%s is not a valid install manifest: %w", path, err)
	}

	if manifest.Version != manifestVersion {
		return nil, fmt.Errorf("%s has manifest version %d; this hep reads version %d",
			path, manifest.Version, manifestVersion)
	}

	if manifest.Installs == nil {
		manifest.Installs = map[string]*Install{}
	}

	if err = manifest.settle(); err != nil {
		return nil, err
	}

	return manifest, nil
}

// settle resolves pending writes from the files' content: a file with the
// write's result takes the next record; a file still as before keeps the old
// record (and loses the backup the write took); a file changed otherwise
// takes the next record as no longer pristine, so its values conflict rather
// than being overwritten.
func (m *Manifest) settle() error {
	for key, install := range m.Installs {
		for path, record := range install.Files {
			pending := record.Pending
			if pending == nil {
				continue
			}

			content, exists, _, err := readFile(path)
			if err != nil {
				return err
			}

			switch now := fileHash(content, exists); now {
			case pending.To:
				m.adopt(install, path, pending.Next)

				if pending.Removes != "" {
					m.orphans = append(m.orphans, pending.Removes)
				}
			case pending.From:
				record.Pending = nil

				if pending.Creates != "" {
					m.orphans = append(m.orphans, pending.Creates)
				}

				if len(record.Values) == 0 {
					delete(install.Files, path)
				}
			default:
				if pending.Next == nil {
					record.Pending = nil

					continue
				}

				pending.Next.Pristine = false
				m.adopt(install, path, pending.Next)
			}
		}

		if len(install.Files) == 0 {
			delete(m.Installs, key)
		}
	}

	return nil
}

func (m *Manifest) adopt(install *Install, path string, next *FileRecord) {
	if next == nil {
		delete(install.Files, path)

		return
	}

	install.Files[path] = next
}

// abandon drops the pending write of path, which did not land: the backup
// it took goes, and so does a record (and an install) that existed only for
// it.
func (m *Manifest) abandon(install *Install, path string) {
	record := install.Files[path]
	if record == nil || record.Pending == nil {
		return
	}

	if record.Pending.Creates != "" {
		m.orphans = append(m.orphans, record.Pending.Creates)
	}

	record.Pending = nil

	if len(record.Values) == 0 {
		delete(install.Files, path)
	}

	if len(install.Files) > 0 {
		return
	}

	for key, other := range m.Installs {
		if other == install {
			delete(m.Installs, key)
		}
	}
}

// keptBackup is a backup of path that holds content and that no install
// records (one an uninstall kept), or "".
func (m *Manifest) keptBackup(path string, content []byte) (string, error) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return "", err
	}

	prefix := filepath.Base(path) + ".hep-backup-"

	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}

		backup := filepath.Join(filepath.Dir(path), entry.Name())
		if m.records(backup) {
			continue
		}

		body, err := os.ReadFile(backup) //nolint:gosec // G304: a backup hep took next to the file.
		if err != nil {
			return "", err
		}

		if bytes.Equal(body, content) {
			return backup, nil
		}
	}

	return "", nil
}

// records reports whether an install records backup.
func (m *Manifest) records(backup string) bool {
	for _, install := range m.Installs {
		for _, record := range install.Files {
			if record.Backup == backup || (record.Pending != nil && record.Pending.Creates == backup) {
				return true
			}
		}
	}

	return false
}

// fileHash is the hash of a file's content; "" is no file.
func fileHash(content []byte, exists bool) string {
	if !exists {
		return ""
	}

	return digest(content)
}

// save writes the manifest atomically with mode 0600 in a 0700 directory,
// unless it is unchanged, then removes the orphaned backups.
func (m *Manifest) save(dir string) error {
	if err := m.write(dir); err != nil {
		return err
	}

	for _, orphan := range m.orphans {
		if err := os.Remove(orphan); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	m.orphans = nil

	return nil
}

func (m *Manifest) write(dir string) error {
	path := manifestPath(dir)

	if len(m.Installs) == 0 {
		if m.disk == nil {
			return nil
		}

		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		m.disk = nil

		return nil
	}

	body, err := sonic.ConfigStd.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}

	body = append(body, '\n')
	if bytes.Equal(body, m.disk) {
		return nil
	}

	if err = privateManifestDir(dir); err != nil {
		return err
	}

	if err = writeFile(path, body, 0o600); err != nil {
		return err
	}

	m.disk = body

	return nil
}

// sortedKeys lists the install keys in order.
func (m *Manifest) sortedKeys() []string {
	keys := make([]string, 0, len(m.Installs))
	for key := range m.Installs {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}
