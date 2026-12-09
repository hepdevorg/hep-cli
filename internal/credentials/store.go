// Package credentials keeps hep's secrets (gateway keys, refresh tokens) in the
// OS credential store, or, when that is unavailable, in private mode-0600
// files under a mode-0700 directory. Secrets never travel through argv or
// output; callers hand them to the one consumer that needs them.
package credentials

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/zalando/go-keyring"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Service is the OS credential store service every hep secret is filed under.
const Service = "hep"

// maxSecret bounds what hep reads back from a private credential file.
const maxSecret = 64 << 10

var (
	// ErrNotFound means no secret is stored under the name (exit not_found).
	ErrNotFound = exit.New(exit.NotFound, "no stored credential")
	// ErrUnavailable means the OS credential store could not be reached
	// (locked, not configured, no session bus); exit blocked.
	ErrUnavailable = exit.New(exit.Blocked, "the OS credential store is unavailable")
	// ErrTooLarge means the OS credential store refused the secret's size; the
	// store works, so hep does not fall back to a file.
	ErrTooLarge = exit.New(
		exit.Blocked,
		"the secret is too large for the OS credential store (macOS allows about 2.9 KB)",
	)

	validName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
)

// Keyring is the OS credential store. OS returns the real one. Get and Delete
// report a missing secret as ErrNotFound; Set reports an oversized secret as
// ErrTooLarge; any other error means the store is unavailable.
type Keyring interface {
	Get(service, user string) (string, error)
	Set(service, user, secret string) error
	Delete(service, user string) error
}

type osKeyring struct{}

func (osKeyring) Get(service, user string) (string, error) {
	secret, err := keyring.Get(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrNotFound
	}

	return secret, err
}

func (osKeyring) Set(service, user, secret string) error {
	err := keyring.Set(service, user, secret)
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		return ErrTooLarge
	}

	return err
}

func (osKeyring) Delete(service, user string) error {
	err := keyring.Delete(service, user)
	if errors.Is(err, keyring.ErrNotFound) {
		return ErrNotFound
	}

	return err
}

// OS is the operating system's credential store (Keychain on macOS, the
// Secret Service on Linux).
func OS() Keyring { return osKeyring{} }

// Location says where a secret is kept.
type Location string

const (
	// InKeyring is the OS credential store.
	InKeyring Location = "keyring"
	// InFile is the private file, used when the OS credential store is
	// unavailable.
	InFile Location = "file"
)

// Store files secrets under names such as "gateway-qa".
type Store struct {
	ring Keyring
	dir  string
	// notice, when set, hears of every secret written to a private file,
	// with the file's directory.
	notice func(dir string)
}

// New returns a store using ring, with its private file fallback in dir
// (normally ~/.config/hep/credentials).
func New(ring Keyring, dir string) Store {
	return Store{ring: ring, dir: dir}
}

// Noticing returns s with notice called, with the private directory, after
// each secret s writes to a file there instead of the OS credential store.
func (s Store) Noticing(notice func(dir string)) Store {
	s.notice = notice

	return s
}

func (s Store) path(name string) string { return filepath.Join(s.dir, name+".secret") }

// KeyringAvailable reports whether the OS credential store answers, so a
// caller can tell another program that keeps its own secrets there (Codex)
// to use a file instead.
func (s Store) KeyringAvailable() bool {
	_, err := s.ring.Get(Service, "keyring-probe")

	return err == nil || errors.Is(err, ErrNotFound)
}

// AbsentFromKeyring reports whether the OS credential store answered that it
// holds no secret name; false when it holds one or did not answer.
func (s Store) AbsentFromKeyring(name string) bool {
	_, err := s.ring.Get(Service, name)

	return errors.Is(err, ErrNotFound)
}

// tombstone marks a secret deleted while the keyring was unreachable, so an
// older keyring copy never comes back; a later save clears it.
func (s Store) tombstone(name string) string { return filepath.Join(s.dir, name+".deleted") }

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

func checkName(name string) error {
	if !validName.MatchString(name) {
		return exit.New(exit.Usage, "invalid credential name")
	}

	return nil
}

// Save stores secret under name in the OS credential store, or in the private
// file when that store is unavailable. The file, when present, wins over the
// keyring (Load reads it first), and a successful keyring save removes it, so
// a stale copy never shadows a newer secret.
func (s Store) Save(name string, secret []byte) (Location, error) {
	location, err := s.SaveKeyring(name, secret)
	if !errors.Is(err, ErrUnavailable) {
		return location, err
	}

	return s.saveFile(name, secret)
}

// SaveKeyring stores secret under name in the OS credential store only, for
// a secret that must never go to a file (the Chat device seat); an
// unavailable store is ErrUnavailable.
func (s Store) SaveKeyring(name string, secret []byte) (Location, error) {
	if err := checkName(name); err != nil {
		return "", err
	}

	err := s.ring.Set(Service, name, string(secret))
	switch {
	case err == nil:
		if e := errors.Join(removeIfPresent(s.path(name)), removeIfPresent(s.tombstone(name))); e != nil {
			return InKeyring, fmt.Errorf("remove the private credential file: %w", e)
		}

		return InKeyring, nil
	case errors.Is(err, ErrTooLarge):
		return "", ErrTooLarge
	default:
		return "", errors.Join(ErrUnavailable, err)
	}
}

// SaveFile stores secret under name in the private file only, never the OS
// credential store: for a caller that must not write there now (it could not
// first record that it would).
func (s Store) SaveFile(name string, secret []byte) (Location, error) {
	if err := checkName(name); err != nil {
		return "", err
	}

	return s.saveFile(name, secret)
}

func (s Store) saveFile(name string, secret []byte) (Location, error) {
	if len(secret) > maxSecret {
		return "", exit.New(exit.Blocked, "the secret is larger than a private credential file can hold")
	}

	// No keyring purge here: the file already takes precedence, and a purge
	// could remove a newer secret a concurrent save just put in the keyring.
	// An existing tombstone stays until a keyring save or a Delete. A file in
	// place whose directory did not sync is saved: it is the one Load reads.
	if err := s.writeFile(name, secret); err != nil && !errors.Is(err, ErrNotDurable) {
		return "", err
	}

	if s.notice != nil {
		s.notice(s.dir)
	}

	return InFile, nil
}

// Load reads the secret stored under name: the private file first, then the
// OS credential store unless the secret was deleted while the keyring was
// unreachable. A secret that may sit in an unreachable keyring is
// ErrUnavailable, not ErrNotFound.
func (s Store) Load(name string) ([]byte, Location, error) {
	if err := checkName(name); err != nil {
		return nil, "", err
	}

	body, err := s.readFile(name)
	if err == nil {
		return body, InFile, nil
	}

	if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}

	tombstoned, err := s.tombstoned(name)
	if err != nil {
		return nil, "", err
	}

	if tombstoned {
		// Only Delete and Save clear the keyring copy: a Load purging it could
		// race a concurrent Save and delete the new secret.
		return nil, "", ErrNotFound
	}

	secret, err := s.loadKeyring(name)
	if err != nil {
		return nil, "", err
	}

	return secret, InKeyring, nil
}

// LoadKeyring reads the OS keyring entry directly. A caller retiring an
// older entry can account for it even when a private file hides it.
func (s Store) LoadKeyring(name string) ([]byte, error) {
	if err := checkName(name); err != nil {
		return nil, err
	}

	return s.loadKeyring(name)
}

func (s Store) loadKeyring(name string) ([]byte, error) {
	secret, err := s.ring.Get(Service, name)
	switch {
	case err == nil:
		return []byte(secret), nil
	case errors.Is(err, ErrNotFound):
		return nil, ErrNotFound
	default:
		return nil, errors.Join(ErrUnavailable, err)
	}
}

// tombstoned reports the deletion marker. Only a private regular file owned
// by this user counts; anything else at that path, and any error other than
// its absence, fails closed.
func (s Store) tombstoned(name string) (bool, error) {
	target := s.tombstone(name)

	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, exit.With(exit.Blocked, fmt.Errorf("check the credential deletion marker: %w", err))
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
		return false, exit.New(exit.Blocked, target+" must be a regular mode-0600 file owned by you")
	}

	return true, nil
}

// Delete removes the secret from both places. A secret stored nowhere is not
// an error. When the private file exists (no keyring when it was saved), Delete first
// records a durable tombstone, then removes the file, then the keyring copy;
// the tombstone stays while the keyring is unreachable, so an older keyring
// copy can never come back, until a keyring save or a Delete that reaches
// the keyring clears it. With no file and no tombstone, an unreachable
// keyring is ErrUnavailable.
func (s Store) Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}

	hasFile := false
	if _, err := os.Lstat(s.path(name)); err == nil {
		hasFile = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if hasFile {
		if err := s.writeTombstone(name); err != nil {
			return err
		}

		if err := removeIfPresent(s.path(name)); err != nil {
			return err
		}
	}

	ringErr := s.deleteKeyring(name)
	if ringErr == nil {
		return removeIfPresent(s.tombstone(name))
	}

	tombstoned, err := s.tombstoned(name)
	if err != nil {
		return err
	}

	if tombstoned {
		return nil
	}

	return ringErr
}

// DeleteKeyring removes only the OS keyring entry. A caller retiring an
// older entry must leave an unrelated private file and its marker intact.
func (s Store) DeleteKeyring(name string) error {
	if err := checkName(name); err != nil {
		return err
	}

	return s.deleteKeyring(name)
}

func (s Store) deleteKeyring(name string) error {
	err := s.ring.Delete(Service, name)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return errors.Join(ErrUnavailable, err)
	}

	return nil
}

// writeTombstone makes the deletion marker durable (file and directory
// entry) before the caller removes the private file. An existing marker must
// be a private regular file; it is opened without following symlinks or
// blocking on a FIFO.
func (s Store) writeTombstone(name string) (resultErr error) {
	if err := s.privateDir(false); err != nil {
		return err
	}

	target := s.tombstone(name)

	//nolint:gosec // G304: hep's own deletion marker, opened without following symlinks.
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return exit.With(exit.Blocked, fmt.Errorf("record the credential deletion marker: %w", err))
	}

	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return err
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
		return exit.New(exit.Blocked, target+" must be a regular mode-0600 file owned by you")
	}

	if err = file.Sync(); err != nil {
		return err
	}

	return syncDir(s.dir)
}

func syncDir(path string) (resultErr error) {
	dir, err := os.Open(path) //nolint:gosec // G304: hep's own private credential directory.
	if err != nil {
		return err
	}

	defer func() { resultErr = errors.Join(resultErr, dir.Close()) }()

	return dir.Sync()
}

// privateDir checks (and creates) the fallback directory: a real directory,
// not a symlink, owned by this user, with no group or other access.
func (s Store) privateDir(create bool) error { return privateDir(s.dir, create) }

func privateDir(dir string, create bool) error {
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}

	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}

	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
		return exit.New(exit.Blocked, dir+" must be a private real directory owned by you (chmod 700)")
	}

	return nil
}

func ownedByMe(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && int(stat.Uid) == os.Getuid()
}

func (s Store) writeFile(name string, secret []byte) error {
	return WritePrivateFile(s.path(name), secret)
}

// WritePrivateFile writes secret to path with the checks of the fallback
// store: path's directory is created mode 0700 and must be a private real
// directory owned by this user; an existing path must be a regular mode-0600
// file owned by this user (never followed through a symlink); the new file
// is always mode 0600, written to a temporary file and renamed into place.
func WritePrivateFile(target string, secret []byte) (resultErr error) {
	dir := filepath.Dir(target)
	if err := privateDir(dir, true); err != nil {
		return err
	}

	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
			return exit.New(exit.Blocked, target+" must be a regular mode-0600 file owned by you")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	file, err := os.CreateTemp(dir, ".secret-*")
	if err != nil {
		return err
	}

	temp := file.Name()

	defer func() {
		if e := os.Remove(temp); e != nil && !errors.Is(e, os.ErrNotExist) {
			resultErr = errors.Join(resultErr, e)
		}
	}()

	if err = file.Chmod(0o600); err == nil {
		_, err = file.Write(secret)
	}

	if err == nil {
		err = file.Sync()
	}

	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}

	// Rename replaces a symlink planted at target rather than following it;
	// syncing the directory makes the new entry durable. Once renamed the file
	// is in place: a failed sync is ErrNotDurable, not a failed write.
	if err = os.Rename(temp, target); err != nil {
		return err
	}

	if err = syncDir(dir); err != nil {
		return errors.Join(ErrNotDurable, err)
	}

	return nil
}

// ErrNotDurable is a private file written and in place whose directory could
// not be synced, so the new entry may not survive a crash.
var ErrNotDurable = errors.New("written, but syncing its directory failed")

// SyncDir makes the entries of the private directory dir durable.
func SyncDir(dir string) error { return syncDir(dir) }

func (s Store) readFile(name string) ([]byte, error) { return ReadPrivateFile(s.path(name)) }

// ReadPrivateFile reads a secret WritePrivateFile wrote, with the same
// checks: a private real directory and a regular mode-0600 file owned by
// this user, never followed through a symlink.
func ReadPrivateFile(target string) (body []byte, resultErr error) {
	if err := privateDir(filepath.Dir(target), false); err != nil {
		return nil, err
	}

	//nolint:gosec // G304: hep's own credential file, opened without following symlinks.
	file, err := os.OpenFile(target, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, exit.New(exit.Blocked, target+" must be a regular mode-0600 file owned by you, not a symlink")
		}

		return nil, err
	}

	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
		return nil, exit.New(exit.Blocked, target+" must be a regular mode-0600 file owned by you")
	}

	body, err = io.ReadAll(io.LimitReader(file, maxSecret+1))
	if err != nil {
		return nil, err
	}

	if len(body) > maxSecret {
		return nil, fmt.Errorf("%s is larger than a credential can be", target)
	}

	return body, nil
}
