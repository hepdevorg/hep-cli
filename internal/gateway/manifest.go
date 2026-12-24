package gateway

import (
	"bytes"
	"encoding/json"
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

// manifestVersion is the manifest's schema version. A manifest of a version
// before manifestBase is not read: hep starts from an empty one, and says so
// when it held installs. A later version is refused: a newer hep wrote it.
// Version 4 keys omp installs per profile ("<product>/<env>/omp:<profile>").
// Version 5 has the same schema with Registry skill receipts a version 4 hep
// forgets without removing the skill, or cannot update (Manifest.schema); a manifest without
// any is still written as version 4, which an older hep reads.
const (
	manifestVersion = 5
	manifestBase    = 4
)

// ProductGateway is hepos Gateway's product ID.
const ProductGateway = "gateway"

// Manifest records everything `hep install` wrote, so a re-run changes
// only what differs, a person's edit is never overwritten silently, and
// uninstall restores what was there before. A secret value is recorded only
// by its hash; a Previous value can still hold a person's own credential, so
// the manifest is mode 0600 in a private 0700 directory.
type Manifest struct {
	// Installs is keyed by "<product>/<env>/<target>" (Install.Target).
	Installs map[string]*Install `json:"installs"`
	// disk is the manifest as last read or written; an unchanged manifest is
	// not rewritten.
	disk []byte
	// orphans are backups hep no longer needs: of writes that never landed,
	// or restored byte for byte. They go once the manifest no longer names
	// them, and only while still exactly what hep left.
	orphans []orphan
	// spared are orphans that changed since, so they stay.
	spared []KeptBackup
	// stuck are pending writes the last load could not settle; commands that
	// change files refuse until they settle.
	stuck []string
	// unreleased are harness locks hep could not remove after its write
	// landed.
	unreleased []error
	// discarded is set when the manifest on disk was of an earlier version
	// and held installs, which hep no longer manages.
	discarded bool
	Version   int `json:"version"`
}

// orphan is a backup of file to remove: path still holding the bytes with
// hash, and the same file as info when hep read it in this process.
type orphan struct {
	info fs.FileInfo
	file string
	path string
	hash string
}

// Install is one product installed into one harness for one environment.
type Install struct {
	InstalledAt time.Time              `json:"installed_at"`
	Files       map[string]*FileRecord `json:"files"`
	Harness     string                 `json:"harness"`
	// HarnessProfile is the omp profile of an omp install
	// (DefaultOMPProfile or a name); empty for every other harness.
	HarnessProfile string `json:"harness_profile,omitempty"`
	Env            string `json:"env"`
	Auth           string `json:"auth"`
	// Product is the hepos product ID (ProductGateway for hepos Gateway).
	Product    string `json:"product"`
	Scope      string `json:"scope,omitempty"`
	HepVersion string `json:"hep_version"`
	// HarnessVersion is the harness version detected at install.
	HarnessVersion string `json:"harness_version,omitempty"`
	// SignIn is who signs the harness in to hepos in login mode (SignInHep
	// or SignInHarness); empty in key mode.
	SignIn string `json:"sign_in,omitempty"`
	// StoreEnv is the environment that located the harness's own stores at
	// install (OpenCode's credential database), so signing out later
	// reaches the same ones.
	StoreEnv map[string]string `json:"store_env,omitempty"`
	// Packages are what the product installed through its own tools (the
	// Registry's agents and skills); uninstall removes them with the same
	// tools before it restores the files.
	Packages []Package `json:"packages,omitempty"`
	// stuck are this install's pending writes the last load could not
	// settle.
	stuck []string
}

// RecoveryPending lists the earlier changes of the install hep could not
// finish; commands that change files refuse until they are.
func (i *Install) RecoveryPending() []string { return i.stuck }

// Target is the install's harness and, for omp, its profile ("omp:work").
func (i *Install) Target() string { return Target(i.Harness, i.HarnessProfile) }

// Matches reports whether name, a harness ID or a Target, selects the install.
func (i *Install) Matches(name string) bool { return MatchesTarget(name, i.Target()) }

// stick records a pending write of install the load could not settle.
func (m *Manifest) stick(install *Install, reason string) {
	m.stuck = append(m.stuck, reason)
	install.stuck = append(install.stuck, reason)
}

// FileRecord is one file hep changed.
type FileRecord struct {
	// Pending is a write hep started and may not have finished.
	Pending *Pending `json:"pending,omitempty"`
	// Backup is the copy of the file taken before hep's first change; empty
	// when the file did not exist, and never taken of a secret file.
	Backup string `json:"backup,omitempty"`
	// BackupHash is the hash of the bytes hep backed up; uninstall restores
	// the backup only while it still has them.
	BackupHash string `json:"backup_hash,omitempty"`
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
	// Moves is the path the record moves to once the write landed (another
	// path to the same file); empty keeps it where it is.
	Moves string `json:"moves,omitempty"`
	// Target is the file the write went to (the path resolved); the write
	// settles only while the path still resolves to it.
	Target string `json:"target,omitempty"`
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
	// Yields: a value the person changed since is theirs (Item.Yields).
	Yields bool `json:"yields,omitempty"`
}

// key names a value within its file.
func (v ValueRecord) key() string { return string(v.Kind) + ":" + fmt.Sprintf("%q", v.Path) }

// installKey is "<product>/<env>/<target>".
func installKey(product, env, target string) string { return product + "/" + env + "/" + target }

// manifestDir is ~/.config/hep/gateway.
func manifestDir(dir string) string { return filepath.Join(dir, "gateway") }

// manifestPath is ~/.config/hep/gateway/install.json.
func manifestPath(dir string) string { return filepath.Join(manifestDir(dir), "install.json") }

// backupDir is ~/.config/hep/gateway/backups, where hep keeps the backups of
// harness files: outside the directories it edits, where a project's backup
// next to its settings could be committed.
func backupDir(dir string) string { return filepath.Join(manifestDir(dir), "backups") }

// installLock is the lock every command that changes harness files holds.
const installLock = "install.lock"

// lockWait bounds how long a command waits for another one to finish.
const lockWait = 30 * time.Second

// lock takes the exclusive install lock on hep's gateway directory, waiting
// up to wait for another hep process to release it.
func lock(dir string, wait time.Duration) (*os.File, error) {
	return lockNamed(dir, installLock, "changing harness configuration", wait)
}

// lockNamed takes the exclusive lock name in hep's gateway directory,
// waiting up to wait for another hep process to release it; what names the
// work the lock guards when the wait runs out.
func lockNamed(dir, name, what string, wait time.Duration) (*os.File, error) {
	if err := privateManifestDir(dir); err != nil {
		return nil, err
	}

	return lockPath(filepath.Join(manifestDir(dir), name), what, wait)
}

// LockFile takes the exclusive lock of the file path in a private directory of
// hep's, which it creates, waiting up to wait for another hep process to
// release it; what names the work the lock guards when the wait runs out. The
// returned function releases it.
func LockFile(path, what string, wait time.Duration) (func(), error) {
	if err := privateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}

	file, err := lockPath(path, what, wait)
	if err != nil {
		return nil, err
	}

	return func() { unlock(file) }, nil
}

func lockPath(path, what string, wait time.Duration) (*os.File, error) {
	//nolint:gosec // G304: hep's own lock file under one of its private directories.
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}

	retry := time.NewTicker(50 * time.Millisecond)
	defer retry.Stop()

	timeout := time.NewTimer(wait)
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
				"another hep command is "+what+" ("+path+"); re-run once it finishes"),
				file.Close())
		}
	}
}

// unlock releases the lock, then closes its file: closing alone leaves it
// held while a child another goroutine is forking still shares the file.
func unlock(file *os.File) {
	//nolint:errcheck,gosec // Closing releases the lock even when unlocking reports an error; nothing is left to undo.
	unix.Flock(int(file.Fd()), unix.LOCK_UN)
	//nolint:errcheck,gosec // Closing releases the lock even when it reports an error; nothing is left to undo.
	file.Close()
}

// privateManifestDir creates hep's gateway and backups directories and keeps
// them real directories owned by this user with no group or other access,
// and the manifest mode 0600.
func privateManifestDir(dir string) error {
	for _, path := range []string{manifestDir(dir), backupDir(dir)} {
		if err := privateDir(path); err != nil {
			return err
		}
	}

	manifest := manifestPath(dir)

	info, err := os.Lstat(manifest)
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

// privateDir creates path and keeps it a real directory owned by this user
// with no group or other access.
func privateDir(path string) error {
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
		return os.Chmod(path, info.Mode().Perm()&0o700)
	}

	return nil
}

func ownedByMe(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && int(stat.Uid) == os.Getuid()
}

// loadManifest reads the manifest under hep's config dir and settles the
// writes it records as pending. A missing manifest is empty, and so is one
// of an earlier version (discarded is set when it held installs): hep does
// not read it, and the next save replaces it. One of a later version, or of
// this version with an install not keyed "<product>/<env>/<target>" (an omp
// install names a valid profile, no other one names any), is an error.
func loadManifest(dir string) (*Manifest, error) {
	manifest, err := readManifest(dir)
	if err != nil {
		return nil, err
	}

	if err = manifest.settle(); err != nil {
		return nil, err
	}

	return manifest, nil
}

// readManifest leaves pending writes as recorded. Diagnostics must not
// settle them, sync directories or treat an in-progress install as complete.
func readManifest(dir string) (*Manifest, error) {
	path := manifestPath(dir)

	body, exists, _, err := readFile(path)
	if err != nil {
		return nil, err
	}

	empty := &Manifest{Version: manifestVersion, Installs: map[string]*Install{}, disk: body}
	if !exists {
		return empty, nil
	}

	var header struct {
		Installs json.RawMessage `json:"installs"`
		Version  int             `json:"version"`
	}

	if err = sonic.Unmarshal(body, &header); err != nil {
		return nil, fmt.Errorf("%s is not a valid install manifest: %w", path, err)
	}

	if header.Version > manifestVersion {
		return nil, exit.New(exit.Blocked, path+" was written by a newer hep; upgrade hep")
	}

	if header.Version < manifestBase {
		empty.discarded = heldInstalls(header.Installs)

		return empty, nil
	}

	manifest := &Manifest{disk: body}
	if err = sonic.Unmarshal(body, manifest); err != nil {
		return nil, fmt.Errorf("%s is not a valid install manifest: %w", path, err)
	}

	if manifest.Installs == nil {
		manifest.Installs = map[string]*Install{}
	}

	for key, install := range manifest.Installs {
		if install == nil || install.Product == "" || install.Env == "" || install.Harness == "" ||
			key != installKey(install.Product, install.Env, install.Target()) ||
			(install.HarnessProfile == "") == ompProfiled(install.Harness) ||
			(install.HarnessProfile != "" && CheckOMPProfile(install.HarnessProfile) != nil) {
			return nil, fmt.Errorf("%s is not a valid install manifest: the install %q is not keyed "+
				"<product>/<env>/<target>", path, key)
		}
	}

	return manifest, nil
}

// heldInstalls reports whether the installs of a manifest of another
// version held any (when they cannot be read, assume they did).
func heldInstalls(raw json.RawMessage) bool {
	var installs map[string]json.RawMessage
	if len(raw) == 0 || sonic.Unmarshal(raw, &installs) != nil {
		return len(raw) > 0 && string(raw) != "null"
	}

	return len(installs) > 0
}

// discardedWarning is said once per command when hep set aside the manifest
// at path, of an earlier version, that held installs.
func discardedWarning(path string) string {
	return path + " is from an earlier hep and is set aside: earlier installs are no longer " +
		"managed by hep (uninstall will not restore their files)"
}

// releaseErr reports the harness locks hep could not remove after its
// writes landed.
func (m *Manifest) releaseErr() error {
	if len(m.unreleased) == 0 {
		return nil
	}

	return exit.With(exit.Failure, errors.Join(m.unreleased...))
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

			// Settle only against the file hep wrote.
			target, err := resolve(path)
			if err != nil {
				return err
			}

			if pending.Target != "" && target != pending.Target {
				m.stick(install, fmt.Sprintf("%s: hep wrote %s, but the path now resolves to %s",
					path, pending.Target, target))

				continue
			}

			content, exists, _, err := readFile(path)
			if err != nil {
				return err
			}

			switch now := fileHash(content, exists); now {
			case pending.To:
				// The write is visible; it counts once it is durable too.
				// Uninstall prunes the directories it created, so the nearest
				// one left holds the change.
				if syncNearest(filepath.Dir(target)) != nil {
					m.stick(install, path+": its directory cannot be synced")

					continue
				}

				m.adopt(install, path, pending)

				if pending.Removes != "" {
					m.orphans = append(m.orphans, orphan{file: path, path: pending.Removes, hash: record.BackupHash})
				}
			case pending.From:
				m.abandon(install, path, true)
			default:
				if pending.Next == nil {
					record.Pending = nil

					continue
				}

				pending.Next.Pristine = false
				m.adopt(install, path, pending)
			}
		}

		if len(install.Files) == 0 && len(install.Packages) == 0 {
			delete(m.Installs, key)
		}
	}

	return nil
}

// unsettled refuses a command that changes files while earlier writes have
// not settled.
func (m *Manifest) unsettled() error {
	if len(m.stuck) == 0 {
		return nil
	}

	return exit.New(exit.Blocked, "hep has not finished earlier changes; nothing was changed:\n  "+
		strings.Join(m.stuck, "\n  ")+"\nfix that (or point the path back) and re-run")
}

// adopt makes a landed write's next record the file's record, under the
// path it moves to (a re-run through another path to the same file).
func (m *Manifest) adopt(install *Install, path string, pending *Pending) {
	delete(install.Files, path)

	if pending.Next == nil {
		return
	}

	if pending.Moves != "" {
		path = pending.Moves
	}

	pending.Next.Pending = nil
	install.Files[path] = pending.Next
}

// abandon drops the pending write of path, which did not land: the backup
// it took goes when hep created it, and so does a record (and an install)
// that existed only for the write.
func (m *Manifest) abandon(install *Install, path string, created bool) {
	record := install.Files[path]
	if record == nil || record.Pending == nil {
		return
	}

	// The backup holds the file as it was before the write.
	if created && record.Pending.Creates != "" {
		m.orphans = append(m.orphans, orphan{file: path, path: record.Pending.Creates, hash: record.Pending.From})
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

// fileHash is the hash of a file's content; "" is no file.
func fileHash(content []byte, exists bool) string {
	if !exists {
		return ""
	}

	return digest(content)
}

// save writes the manifest atomically with mode 0600 in a 0700 directory,
// unless it is unchanged, then removes the orphaned backups that are still
// exactly what hep left; the others are spared.
func (m *Manifest) save(dir string) error {
	if err := m.write(dir); err != nil {
		return err
	}

	for _, o := range m.orphans {
		_, info, err := readBackup(o.path, o.hash)
		if errors.Is(err, errBackupChanged) || (info != nil && o.info != nil && !os.SameFile(info, o.info)) {
			m.spared = append(m.spared, KeptBackup{File: o.file, Backup: o.path, Changed: true})

			continue
		}

		if err != nil {
			return err
		}

		if info == nil {
			continue
		}

		if err = os.Remove(o.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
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

	m.Version = m.schema()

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

	if err = writeFile(path, body, 0o600, nil); err != nil {
		return err
	}

	m.disk = body

	return nil
}

// schema is the lowest version whose readers handle what the manifest holds:
// a version 4 hep knows no skill in a directory of Hermes's or OpenClaw's
// own, none for omp, and one receipt per skill and harness.
func (m *Manifest) schema() int {
	type placement struct{ name, source, harness string }

	for _, install := range m.Installs {
		seen := map[placement]bool{}

		for _, p := range install.Packages {
			if p.Kind != PackageSkill {
				continue
			}

			if id, _ := ParseTarget(p.Harness); ompProfiled(id) {
				return manifestVersion
			}

			own, ok := LookupOwnSkills(p.Harness)
			if !ok {
				continue
			}

			at := placement{p.Name, p.Source, p.Harness}
			if own.Copies || seen[at] {
				return manifestVersion
			}

			seen[at] = true
		}
	}

	return manifestBase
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
