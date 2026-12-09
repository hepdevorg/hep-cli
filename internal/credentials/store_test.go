package credentials_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// fakeKeyring is an in-memory OS credential store. broken makes every call
// fail as an unreachable Secret Service does; setFails fails only writes;
// tooLarge refuses writes as the macOS Keychain does for big secrets.
type fakeKeyring struct {
	secrets  map[string]string
	broken   bool
	setFails bool
	tooLarge bool
	// onDelete runs inside Delete, before it takes effect.
	onDelete func()
}

var errUnavailable = errors.New("org.freedesktop.secrets was not provided")

func newRing() *fakeKeyring { return &fakeKeyring{secrets: map[string]string{}} }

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
	switch {
	case f.broken || f.setFails:
		return errUnavailable
	case f.tooLarge:
		return credentials.ErrTooLarge
	}

	f.secrets[service+"/"+user] = secret

	return nil
}

func (f *fakeKeyring) Delete(service, user string) error {
	if f.onDelete != nil {
		f.onDelete()
	}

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

	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(newRing(), dir)

	location, err := store.Save("gateway-qa", []byte("hep-v1-secret"))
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

	_, _, err = store.Load("gateway-qa")
	if !errors.Is(err, credentials.ErrNotFound) || exit.CodeOf(err) != exit.NotFound {
		t.Fatalf("Load after Delete = %v; want ErrNotFound (exit not_found)", err)
	}

	if err = store.Delete("gateway-qa"); err != nil {
		t.Fatalf("deleting an absent secret: %v", err)
	}
}

// Without a reachable keyring, a secret goes to a private file, and the
// store tells its notice; a keyring-only save refuses and writes nothing.
func TestUnavailableKeyringUsesAPrivateFile(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "credentials")

	var noticed []string

	store := credentials.New(&fakeKeyring{broken: true}, dir).Noticing(func(d string) { noticed = append(noticed, d) })

	_, err := store.SaveKeyring("gateway-qa", []byte("hep-v1-secret"))
	if !errors.Is(err, credentials.ErrUnavailable) || exit.CodeOf(err) != exit.Blocked {
		t.Fatalf("SaveKeyring = %v; want ErrUnavailable (exit blocked)", err)
	}

	if _, err = os.Stat(dir); !errors.Is(err, os.ErrNotExist) || len(noticed) != 0 {
		t.Fatalf("a refused save must write nothing: %v", err)
	}

	_, _, err = store.Load("gateway-qa")
	if !errors.Is(err, credentials.ErrUnavailable) || exit.CodeOf(err) != exit.Blocked {
		t.Fatalf("Load from an unreachable keyring = %v; want ErrUnavailable (exit blocked), not not_found", err)
	}

	if err = store.Delete("gateway-qa"); !errors.Is(err, credentials.ErrUnavailable) {
		t.Fatalf("Delete with an unreachable keyring and no file = %v; want ErrUnavailable", err)
	}

	location, err := store.Save("gateway-qa", []byte("hep-v1-secret"))
	if err != nil || location != credentials.InFile || len(noticed) != 1 || noticed[0] != dir {
		t.Fatalf("Save = %q, %v, notices %v; want the file, one notice for its directory", location, err, noticed)
	}

	assertMode(t, dir, 0o700)
	assertMode(t, filepath.Join(dir, "gateway-qa.secret"), 0o600)

	secret, location, err := store.Load("gateway-qa")
	if err != nil || location != credentials.InFile || string(secret) != "hep-v1-secret" {
		t.Fatalf("Load = %q, %q, %v", secret, location, err)
	}

	if err = store.Delete("gateway-qa"); err != nil {
		t.Fatalf("Delete of the private file with an unreachable keyring = %v; want success", err)
	}

	if _, err = os.Stat(filepath.Join(dir, "gateway-qa.secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Delete must remove the private file: %v", err)
	}
}

// A stale keyring copy (the keyring was unreachable when a newer secret went
// to the file, or when it was deleted) never comes back.
func TestStaleKeyringCopyNeverResurfaces(t *testing.T) {
	t.Parallel()

	ring := newRing()
	store := credentials.New(ring, filepath.Join(t.TempDir(), "credentials"))

	if _, err := store.Save("gateway-qa", []byte("old")); err != nil {
		t.Fatal(err)
	}

	ring.broken = true

	if location, err := store.Save("gateway-qa", []byte("new")); err != nil || location != credentials.InFile {
		t.Fatalf("Save = %q, %v", location, err)
	}

	ring.broken = false

	secret, location, err := store.Load("gateway-qa")
	if err != nil || location != credentials.InFile || string(secret) != "new" {
		t.Fatalf("Load = %q, %q, %v; the keyring's stale copy must not shadow the newer file", secret, location, err)
	}

	ring.broken = true

	if err = store.Delete("gateway-qa"); err != nil {
		t.Fatalf("Delete with an unreachable keyring = %v", err)
	}

	ring.broken = false

	if _, _, err = store.Load("gateway-qa"); !errors.Is(err, credentials.ErrNotFound) {
		t.Fatalf("Load after Delete = %v; the old keyring copy must stay deleted", err)
	}

	if err = store.Delete("gateway-qa"); err != nil || len(ring.secrets) != 0 {
		t.Fatalf("a Delete with the keyring reachable must remove the stale copy: %v, %v", err, ring.secrets)
	}

	if location, err = store.Save("gateway-qa", []byte("newest")); err != nil || location != credentials.InKeyring {
		t.Fatalf("Save after Delete = %q, %v", location, err)
	}

	if secret, _, err = store.Load("gateway-qa"); err != nil || string(secret) != "newest" {
		t.Fatalf("Load after a new keyring Save = %q, %v", secret, err)
	}
}

// A Load that runs while Delete is removing the keyring copy never sees the
// older secret: the tombstone is recorded before the file goes.
func TestLoadDuringDelete(t *testing.T) {
	t.Parallel()

	ring := newRing()
	store := credentials.New(ring, filepath.Join(t.TempDir(), "credentials"))

	if _, err := store.Save("gateway-qa", []byte("old")); err != nil {
		t.Fatal(err)
	}

	ring.broken = true

	if _, err := store.Save("gateway-qa", []byte("new")); err != nil {
		t.Fatal(err)
	}

	ring.broken = false

	var during error

	ring.onDelete = func() {
		ring.onDelete = nil
		_, _, during = store.Load("gateway-qa")
	}

	if err := store.Delete("gateway-qa"); err != nil {
		t.Fatal(err)
	}

	if !errors.Is(during, credentials.ErrNotFound) {
		t.Fatalf("Load during Delete = %v; want ErrNotFound, never the older keyring copy", during)
	}
}

// A fallback save never touches the keyring: the file wins anyway, and a
// purge could remove a newer secret a concurrent save put there.
func TestFallbackSaveLeavesKeyringAlone(t *testing.T) {
	t.Parallel()

	ring := newRing()
	store := credentials.New(ring, filepath.Join(t.TempDir(), "credentials"))

	if _, err := store.Save("gateway-qa", []byte("keyring")); err != nil {
		t.Fatal(err)
	}

	ring.setFails = true

	location, err := store.Save("gateway-qa", []byte("file"))
	if err != nil || location != credentials.InFile {
		t.Fatalf("Save = %q, %v", location, err)
	}

	if ring.secrets[credentials.Service+"/gateway-qa"] != "keyring" {
		t.Fatalf("a fallback save must not purge the keyring: %v", ring.secrets)
	}

	secret, _, err := store.Load("gateway-qa")
	if err != nil || string(secret) != "file" {
		t.Fatalf("Load = %q, %v; the private file wins over the keyring", secret, err)
	}
}

// A FIFO planted as the deletion marker is refused without blocking, and the
// private file stays.
func TestDeleteRefusesFIFOMarker(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(&fakeKeyring{broken: true}, dir)

	if _, err := store.Save("gateway-qa", []byte("secret")); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Mkfifo(filepath.Join(dir, "gateway-qa.deleted"), 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)

	go func() { done <- store.Delete("gateway-qa") }()

	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO deletion marker must be refused")
		}
	case <-timer.C:
		t.Fatal("Delete blocked on a FIFO marker")
	}

	if _, err := os.Stat(filepath.Join(dir, "gateway-qa.secret")); err != nil {
		t.Fatalf("a refused Delete must keep the private file: %v", err)
	}
}

// With no private file and an unreachable keyring, only a valid marker
// lets Delete report success; a symlink or FIFO there is refused.
func TestInvalidMarkerFailsClosed(t *testing.T) {
	t.Parallel()

	for _, plant := range []func(path string) error{
		func(path string) error { return os.Symlink("/dev/null", path) },
		func(path string) error { return syscall.Mkfifo(path, 0o600) },
	} {
		dir := filepath.Join(t.TempDir(), "credentials")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := plant(filepath.Join(dir, "gateway-qa.deleted")); err != nil {
			t.Fatal(err)
		}

		store := credentials.New(&fakeKeyring{broken: true}, dir)

		if err := store.Delete("gateway-qa"); err == nil {
			t.Fatal("Delete must not succeed on an invalid deletion marker")
		}

		if _, _, err := store.Load("gateway-qa"); err == nil || errors.Is(err, credentials.ErrNotFound) {
			t.Fatalf("Load with an invalid marker = %v; want a refusal, not not_found", err)
		}
	}
}

func TestTooLargeDoesNotFallBack(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(&fakeKeyring{secrets: map[string]string{}, tooLarge: true}, dir)

	if _, err := store.Save("gateway-qa", []byte("big")); !errors.Is(err, credentials.ErrTooLarge) {
		t.Fatalf("Save = %v; want ErrTooLarge", err)
	}

	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a working keyring that refuses the size must not fall back to a file: %v", err)
	}
}

func TestKeyringSaveRemovesOlderFile(t *testing.T) {
	t.Parallel()

	ring := &fakeKeyring{secrets: map[string]string{}, broken: true}
	dir := filepath.Join(t.TempDir(), "credentials")
	store := credentials.New(ring, dir)

	if _, err := store.Save("gateway-qa", []byte("old")); err != nil {
		t.Fatal(err)
	}

	ring.broken = false

	if _, err := store.Save("gateway-qa", []byte("new")); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "gateway-qa.secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the private file must go once the keyring holds the secret: %v", err)
	}
}

func TestRefusesInsecureFiles(t *testing.T) {
	t.Parallel()

	t.Run("shared directory", func(t *testing.T) {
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
		if _, err := store.Save("gateway-qa", []byte("secret")); err == nil {
			t.Fatal("a shared credential directory must be refused")
		}

		if _, err := os.Stat(filepath.Join(dir, "gateway-qa.secret")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a refused save must not write the secret: %v", err)
		}
	})

	t.Run("readable file", func(t *testing.T) {
		t.Parallel()

		dir := filepath.Join(t.TempDir(), "credentials")
		store := credentials.New(&fakeKeyring{broken: true}, dir)

		if _, err := store.Save("gateway-qa", []byte("secret")); err != nil {
			t.Fatal(err)
		}

		//nolint:gosec // G302: readable on purpose, to prove it is refused.
		if err := os.Chmod(filepath.Join(dir, "gateway-qa.secret"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, _, err := store.Load("gateway-qa"); err == nil {
			t.Fatal("a group- or world-readable credential file must be refused")
		}
	})

	t.Run("fifo", func(t *testing.T) {
		t.Parallel()

		dir := filepath.Join(t.TempDir(), "credentials")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		if err := syscall.Mkfifo(filepath.Join(dir, "gateway-qa.secret"), 0o600); err != nil {
			t.Fatal(err)
		}

		store := credentials.New(&fakeKeyring{broken: true}, dir)
		done := make(chan error, 1)

		go func() {
			_, _, err := store.Load("gateway-qa")
			done <- err
		}()

		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()

		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a FIFO must be refused")
			}
		case <-timer.C:
			t.Fatal("Load blocked on a FIFO")
		}
	})

	t.Run("oversized fallback secret", func(t *testing.T) {
		t.Parallel()

		dir := filepath.Join(t.TempDir(), "credentials")
		store := credentials.New(&fakeKeyring{broken: true}, dir)

		if _, err := store.Save("gateway-qa", []byte("readable")); err != nil {
			t.Fatal(err)
		}

		if _, err := store.Save("gateway-qa", make([]byte, 128<<10)); err == nil {
			t.Fatal("a secret Load could not read back must be refused")
		}

		if secret, _, err := store.Load("gateway-qa"); err != nil || string(secret) != "readable" {
			t.Fatalf("a refused save must keep the readable secret: %q, %v", secret, err)
		}
	})

	t.Run("symlinked directory", func(t *testing.T) {
		t.Parallel()

		base := t.TempDir()
		elsewhere := filepath.Join(base, "elsewhere")

		if err := os.Mkdir(elsewhere, 0o700); err != nil {
			t.Fatal(err)
		}

		dir := filepath.Join(base, "credentials")
		if err := os.Symlink(elsewhere, dir); err != nil {
			t.Fatal(err)
		}

		store := credentials.New(&fakeKeyring{broken: true}, dir)
		if _, err := store.Save("gateway-qa", []byte("secret")); err == nil {
			t.Fatal("a symlinked credential directory must be refused on Save")
		}

		if _, _, err := store.Load("gateway-qa"); err == nil || errors.Is(err, credentials.ErrUnavailable) {
			t.Fatalf("a symlinked credential directory must be refused on Load: %v", err)
		}
	})

	t.Run("symlinked file", func(t *testing.T) {
		t.Parallel()

		base := t.TempDir()
		dir := filepath.Join(base, "credentials")

		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		decoy := filepath.Join(base, "decoy")
		if err := os.WriteFile(decoy, []byte("planted"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(decoy, filepath.Join(dir, "gateway-qa.secret")); err != nil {
			t.Fatal(err)
		}

		store := credentials.New(&fakeKeyring{broken: true}, dir)
		if _, _, err := store.Load("gateway-qa"); err == nil {
			t.Fatal("a symlinked credential file must be refused on Load")
		}

		if _, err := store.Save("gateway-qa", []byte("secret")); err == nil {
			t.Fatal("a symlinked credential file must be refused on Save")
		}

		planted, err := os.ReadFile(decoy) //nolint:gosec // G304: the test's own file.
		if err != nil || string(planted) != "planted" {
			t.Fatalf("Save must never write through a symlink: %q, %v", planted, err)
		}
	})
}

func TestRejectsPathNames(t *testing.T) {
	t.Parallel()

	store := credentials.New(newRing(), t.TempDir())
	for _, name := range []string{"../x", "a/b", "", "UPPER"} {
		if _, err := store.Save(name, []byte("s")); err == nil {
			t.Fatalf("Save(%q) must be refused", name)
		}
	}
}

// TestUnsyncedFileIsSaved: a private file renamed into place whose directory then fails to
// sync is saved (it is the copy Load reads), and WritePrivateFile says it is not yet
// durable.
func TestUnsyncedFileIsSaved(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Without read permission the directory cannot be opened to sync, while files are
	// still written and renamed in it.
	if err := os.Chmod(dir, 0o300); err != nil { //nolint:gosec // G302: a directory that cannot sync.
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
			t.Error(err)
		}
	})

	store := credentials.New(&fakeKeyring{broken: true}, dir)

	location, err := store.Save("gateway-qa", []byte("hep-v1-secret"))
	if err != nil || location != credentials.InFile {
		t.Fatalf("Save with a directory that does not sync = %q, %v; want the file, no error", location, err)
	}

	if _, err = os.Lstat(filepath.Join(dir, "gateway-qa.secret")); err != nil {
		t.Fatalf("the saved file is not in place: %v", err)
	}

	if err = credentials.WritePrivateFile(filepath.Join(dir, "x.secret"), []byte("s")); !errors.Is(err,
		credentials.ErrNotDurable) {
		t.Fatalf("WritePrivateFile with a directory that does not sync = %v, want ErrNotDurable", err)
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
