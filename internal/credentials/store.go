// Package credentials keeps hep's secrets (gateway keys, refresh tokens) in the
// OS credential store, or, only when the person opts in, in private mode-0600
// files under a mode-0700 directory. Secrets never travel through argv or
// output; callers hand them to the one consumer that needs them.
package credentials

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/zalando/go-keyring"
)

// Service is the OS credential store service every hep secret is filed under.
const Service = "hep"

var (
	// ErrNotFound means no secret is stored under the name.
	ErrNotFound = errors.New("no stored credential")
	// ErrNoSecureStorage means the OS credential store is unavailable and the
	// person has not opted in to the private file.
	ErrNoSecureStorage = errors.New(
		"the OS credential store is unavailable; unlock or configure it, or opt in with " +
			"--allow-file-storage to keep the secret in a private mode-0600 file",
	)
	validName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)
)

// Keyring is the OS credential store. OS returns the real one.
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

func (osKeyring) Set(service, user, secret string) error { return keyring.Set(service, user, secret) }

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

// Save stores secret under name in the OS credential store. When that is
// unavailable it writes the private file only if allowFile is set. A
// successful keyring write removes an older private file.
func (s Store) Save(name string, secret []byte, allowFile bool) (Location, error) {
	if !validName.MatchString(name) {
		return "", fmt.Errorf("invalid credential name %q", name)
	}

	err := s.ring.Set(Service, name, string(secret))
	if err == nil {
		if e := os.Remove(s.path(name)); e != nil && !errors.Is(e, os.ErrNotExist) {
			return InKeyring, fmt.Errorf("remove the private credential file: %w", e)
		}

		return InKeyring, nil
	}

	if !allowFile {
		return "", errors.Join(ErrNoSecureStorage, err)
	}

	if err = s.writeFile(name, secret); err != nil {
		return "", err
	}

	return InFile, nil
}

// Load reads the secret stored under name: the OS credential store first,
// then the private file if one exists (it exists only because the person
// opted in when saving).
func (s Store) Load(name string) ([]byte, Location, error) {
	if !validName.MatchString(name) {
		return nil, "", fmt.Errorf("invalid credential name %q", name)
	}

	secret, ringErr := s.ring.Get(Service, name)
	if ringErr == nil {
		return []byte(secret), InKeyring, nil
	}

	body, err := s.readFile(name)
	if err == nil {
		return body, InFile, nil
	}

	if errors.Is(err, os.ErrNotExist) {
		if errors.Is(ringErr, ErrNotFound) {
			return nil, "", ErrNotFound
		}

		return nil, "", errors.Join(ErrNotFound, fmt.Errorf("OS credential store: %w", ringErr))
	}

	return nil, "", err
}

// Delete removes the secret from both places. A secret stored nowhere is not
// an error.
func (s Store) Delete(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid credential name %q", name)
	}

	ringErr := s.ring.Delete(Service, name)
	if errors.Is(ringErr, ErrNotFound) {
		ringErr = nil
	}

	fileErr := os.Remove(s.path(name))
	if errors.Is(fileErr, os.ErrNotExist) {
		fileErr = nil
	}

	return errors.Join(ringErr, fileErr)
}

func (s Store) privateDir() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}

	info, err := os.Lstat(s.dir)
	if err != nil {
		return err
	}

	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s must be a private real directory (chmod 700)", s.dir)
	}

	return nil
}

func (s Store) writeFile(name string, secret []byte) (resultErr error) {
	if err := s.privateDir(); err != nil {
		return err
	}

	target := s.path(name)
	if info, err := os.Lstat(target); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
			return fmt.Errorf("%s must be a regular mode-0600 file", target)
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

	return os.Rename(temp, target)
}

func (s Store) readFile(name string) ([]byte, error) {
	info, err := os.Lstat(s.dir)
	if err != nil {
		return nil, err
	}

	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a private real directory (chmod 700)", s.dir)
	}

	target := s.path(name)

	info, err = os.Lstat(target)
	if err != nil {
		return nil, err
	}

	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s must be a regular mode-0600 file", target)
	}

	return os.ReadFile(target) //nolint:gosec // G304: the path is hep's own private credential file.
}
