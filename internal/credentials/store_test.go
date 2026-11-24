package credentials_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/credentials"
)

// fakeKeyring is an in-memory OS credential store; broken makes every call
// fail as an unavailable Secret Service does.
type fakeKeyring struct {
	secrets map[string]string
	broken  bool
}

var errUnavailable = errors.New("org.freedesktop.secrets was not provided")

func (f *fakeKeyring) Get(service, user string) (string, error) {
	if f.broken {
		return "", errUnavailable
	}

	secret, ok := f.secrets[service+"/"+user]
	if !ok {
		return "", credentials.ErrNotFound
	}

	return secret, nil
}

func (f *fakeKeyring) Set(service, user, secret string) error {
	if f.broken {
		return errUnavailable
	}

	f.secrets[service+"/"+user] = secret

	return nil
}

func (f *fakeKeyring) Delete(service, user string) error {
	if f.broken {
		return errUnavailable
	}

	if _, ok := f.secrets[service+"/"+user]; !ok {
		return credentials.ErrNotFound
	}

	delete(f.secrets, service+"/"+user)

	return nil
}

func TestKeyringRoundTrip(t *testing.T) {
	t.Parallel()

	ring := &fakeKeyring{secrets: map[string]string{}}
	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(ring, dir)

	location, err := store.Save("gateway-qa", []byte("hep-v1-secret"), false)
	if err != nil || location != credentials.InKeyring {
		t.Fatalf("Save = %q, %v; want keyring", location, err)
	}

	if _, err = os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a keyring save must not create the file fallback directory: %v", err)
	}

	secret, location, err := store.Load("gateway-qa")
	if err != nil || location != credentials.InKeyring || string(secret) != "hep-v1-secret" {
		t.Fatalf("Load = %q, %q, %v", secret, location, err)
	}

	if err = store.Delete("gateway-qa"); err != nil {
		t.Fatal(err)
	}

	if _, _, err = store.Load("gateway-qa"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("Load after Delete = %v; want ErrNotFound", err)
	}

	if err = store.Delete("gateway-qa"); err != nil {
		t.Fatalf("deleting an absent secret: %v", err)
	}
}

func TestUnavailableKeyringNeedsOptIn(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(&fakeKeyring{broken: true}, dir)

	if _, err := store.Save("gateway-qa", []byte("hep-v1-secret"), false); !errors.Is(
		err,
		credentials.ErrNoSecureStorage,
	) {
		t.Fatalf("Save without opt-in = %v; want ErrNoSecureStorage", err)
	}

	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused save must write nothing: %v", err)
	}

	location, err := store.Save("gateway-qa", []byte("hep-v1-secret"), true)
	if err != nil || location != credentials.InFile {
		t.Fatalf("Save with opt-in = %q, %v; want file", location, err)
	}

	assertMode(t, dir, 0o700)
	assertMode(t, filepath.Join(dir, "gateway-qa.secret"), 0o600)

	secret, location, err := store.Load("gateway-qa")
	if err != nil || location != credentials.InFile || string(secret) != "hep-v1-secret" {
		t.Fatalf("Load = %q, %q, %v", secret, location, err)
	}

	//nolint:gosec // G302: the test makes the file readable on purpose to prove it is refused.
	if err = os.Chmod(filepath.Join(dir, "gateway-qa.secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, _, err = store.Load("gateway-qa"); err == nil {
		t.Fatal("a group- or world-readable credential file must be refused")
	}
}

func TestKeyringSaveRemovesOlderFile(t *testing.T) {
	t.Parallel()

	ring := &fakeKeyring{secrets: map[string]string{}, broken: true}
	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(ring, dir)

	if _, err := store.Save("gateway-qa", []byte("old"), true); err != nil {
		t.Fatal(err)
	}

	ring.broken = false

	if _, err := store.Save("gateway-qa", []byte("new"), false); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "gateway-qa.secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the private file must go once the keyring holds the secret: %v", err)
	}
}

func TestRefusesSharedDirectory(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "credentials")
	//nolint:gosec // G301: a shared directory on purpose, to prove it is refused.
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G302: undo the umask on purpose.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	store := credentials.New(&fakeKeyring{broken: true}, dir)
	if _, err := store.Save("gateway-qa", []byte("secret"), true); err == nil {
		t.Fatal("a shared credential directory must be refused")
	}
}

func TestRejectsPathNames(t *testing.T) {
	t.Parallel()

	store := credentials.New(&fakeKeyring{secrets: map[string]string{}}, t.TempDir())
	for _, name := range []string{"../x", "a/b", "", "UPPER"} {
		if _, err := store.Save(name, []byte("s"), true); err == nil {
			t.Fatalf("Save(%q) must be refused", name)
		}
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %o; want %o", path, got, want)
	}
}
