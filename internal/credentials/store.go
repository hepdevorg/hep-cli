// Package credentials keeps hep's secrets (gateway keys, refresh tokens) in the
// OS credential store, or, only when the person opts in, in private mode-0600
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
	// ErrNoSecureStorage means the OS credential store is unavailable and the
	// person has not opted in to the private file (exit blocked).
	ErrNoSecureStorage = exit.New(exit.Blocked,
		"the OS credential store is unavailable; unlock or configure it, or opt in with "+
			"--allow-file-storage to keep the secret in a private mode-0600 file")
	// ErrTooLarge means the OS credential store refused the secret's size; the
	// store works, so hep does not fall back to a file.
	ErrTooLarge = errors.New("the secret is too large for the OS credential store")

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
	// InFile is the opted-in private file.
	InFile Location = "file"
)

// Store files secrets under names such as "gateway-qa".
type Store struct {
	ring Keyring
	dir  string
}

// New returns a store using ring, with its private file fallback in dir
// (normally ~/.config/hep/credentials).
func New(ring Keyring, dir string) Store {
	return Store{ring: ring, dir: dir}
}

func (s Store) path(name string) string { return filepath.Join(s.dir, name+".secret") }

func checkName(name string) error {
	if !validName.MatchString(name) {
		return exit.New(exit.Usage, "invalid credential name")
	}

	return nil
}

// Save stores secret under name in the OS credential store. When that is
// unavailable it writes the private file only if allowFile is set, and then
// removes any older keyring copy so Load cannot return a stale secret. A
// successful keyring write removes an older private file.
func (s Store) Save(name string, secret []byte, allowFile bool) (Location, error) {
	if err := checkName(name); err != nil {
		return "", err
	}

	err := s.ring.Set(Service, name, string(secret))
	if err == nil {
		if e := os.Remove(s.path(name)); e != nil && !errors.Is(e, os.ErrNotExist) {
			return InKeyring, fmt.Errorf("remove the private credential file: %w", e)
		}

		return InKeyring, nil
	}

	if errors.Is(err, ErrTooLarge) {
		return "", ErrTooLarge
	}

	if !allowFile {
		return "", errors.Join(ErrNoSecureStorage, err)
	}

	if err = s.writeFile(name, secret); err != nil {
		return "", err
	}

	if e := s.ring.Delete(Service, name); e != nil && !errors.Is(e, ErrNotFound) {
		// The keyring was unreachable a moment ago; a stale copy there would
		// shadow the file. Say so rather than leave it silently.
		return InFile, fmt.Errorf("stored in the private file, but could not check the OS credential store "+
			"for an older copy (%w); remove the %q entry of service %q there", e, name, Service)
	}

	return InFile, nil
}

// Load reads the secret stored under name: the OS credential store first,
// then the private file if one exists (it exists only because the person
// opted in when saving). A secret that may sit in an unreachable keyring is
// ErrUnavailable, not ErrNotFound.
func (s Store) Load(name string) ([]byte, Location, error) {
	if err := checkName(name); err != nil {
		return nil, "", err
	}

	secret, ringErr := s.ring.Get(Service, name)
	if ringErr == nil {
		return []byte(secret), InKeyring, nil
	}

	body, err := s.readFile(name)
	if err == nil {
		return body, InFile, nil
	}

	if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}

	if errors.Is(ringErr, ErrNotFound) {
		return nil, "", ErrNotFound
	}

	return nil, "", errors.Join(ErrUnavailable, ringErr)
}

// Delete removes the secret from both places. A secret stored nowhere is not
// an error. With the keyring unreachable, removing the private file is
// enough when there was one (the keyring could not have been used to store
// it); otherwise ErrUnavailable.
func (s Store) Delete(name string) error {
	if err := checkName(name); err != nil {
		return err
	}

	fileErr := os.Remove(s.path(name))
	removedFile := fileErr == nil

	if errors.Is(fileErr, os.ErrNotExist) {
		fileErr = nil
	}

	ringErr := s.ring.Delete(Service, name)

	switch {
	case ringErr == nil, errors.Is(ringErr, ErrNotFound):
		ringErr = nil
	case removedFile:
		ringErr = nil
	default:
		ringErr = errors.Join(ErrUnavailable, ringErr)
	}

	return errors.Join(fileErr, ringErr)
}

// privateDir checks (and creates) the fallback directory: a real directory,
// not a symlink, owned by this user, with no group or other access.
func (s Store) privateDir(create bool) error {
	if create {
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return err
		}
	}

	info, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}

	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
		return fmt.Errorf("%s must be a private real directory owned by you (chmod 700)", s.dir)
	}

	return nil
}

func ownedByMe(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && int(stat.Uid) == os.Getuid()
}

func (s Store) writeFile(name string, secret []byte) (resultErr error) {
	if err := s.privateDir(true); err != nil {
		return err
	}

	target := s.path(name)
	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
			return fmt.Errorf("%s must be a regular mode-0600 file owned by you", target)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	file, err := os.CreateTemp(s.dir, ".secret-*")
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

	// Rename replaces a symlink planted at target rather than following it.
	return os.Rename(temp, target)
}

func (s Store) readFile(name string) (body []byte, resultErr error) {
	if err := s.privateDir(false); err != nil {
		return nil, err
	}

	target := s.path(name)

	//nolint:gosec // G304: hep's own credential file, opened without following symlinks.
	file, err := os.OpenFile(target, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s must be a regular mode-0600 file owned by you, not a symlink", target)
		}

		return nil, err
	}

	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || !ownedByMe(info) {
		return nil, fmt.Errorf("%s must be a regular mode-0600 file owned by you", target)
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
