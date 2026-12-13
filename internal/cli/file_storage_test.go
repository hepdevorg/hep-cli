package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// fileNotice is the stderr line of a command that kept what in dir.
func fileNotice(what, dir string) string {
	return "hep: the OS credential store is unavailable; keeping " + what + " in " + dir + " (mode 0600)\n"
}

// requirePrivate fails unless rel is a mode-0600 file in a mode-0700
// directory.
func requirePrivate(f *fixture, rel string) {
	f.t.Helper()

	file, err := os.Lstat(f.path(rel))
	if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0o600 {
		f.t.Fatalf("%s is not a private file: %v", rel, err)
	}

	dir, err := os.Lstat(filepath.Dir(f.path(rel)))
	if err != nil || dir.Mode().Perm() != 0o700 {
		f.t.Fatalf("%s is not in a private directory: %v", rel, err)
	}
}

// TestStorageWithoutKeyringIsAPrivateFile: with no OS credential store,
// commands that store a secret keep it in a private file, say so once on
// stderr, and later commands read it.
func TestStorageWithoutKeyringIsAPrivateFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true

	stdout, stderr, code := f.run("", "login", "--json")
	if code != 0 {
		t.Fatalf("login without a keyring = %d, %q", code, stderr)
	}

	var report map[string]any
	if err := sonic.UnmarshalString(stdout, &report); err != nil || report["storage"] != "file" {
		t.Errorf("login --json = %q, %v; want one document with storage file", stdout, err)
	}

	sessions := f.path(".local/state/hep/session/credentials")
	if notice := fileNotice("hep's sign-in", sessions); strings.Count(stderr, notice) != 1 ||
		strings.Contains(stdout, "credential store") {
		t.Errorf("login stderr = %q; want %q once, and nothing on stdout", stderr, notice)
	}

	session := ".local/state/hep/session/credentials/session-qa.hepinfra.dev.secret"
	requirePrivate(f, session)

	refresh := f.issuer.refreshToken()
	if !strings.Contains(f.read(session), refresh) || strings.Contains(stdout+stderr, refresh) {
		t.Fatal("the sign-in is not in its file, or was printed")
	}

	key := scopedKey("f")

	stdout, stderr, code = f.run(key+"\n", "key", "store", "todo", "--key-stdin")
	if code != 0 || strings.Contains(stdout+stderr, key) {
		t.Fatalf("key store without a keyring = %d, %q", code, stderr)
	}

	keys := f.path(".config/hep/credentials")
	if notice := fileNotice("hep's keys", keys); strings.Count(stderr, notice) != 1 {
		t.Errorf("key store stderr = %q; want %q once", stderr, notice)
	}

	requirePrivate(f, ".config/hep/credentials/todo-qa.hepinfra.dev.secret")

	if f.read(".config/hep/credentials/todo-qa.hepinfra.dev.secret") != key {
		t.Error("the key file does not hold the key")
	}

	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	token, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hepinfra.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	if code != 0 || token == "" {
		t.Fatalf("a later command could not use the sign-in in its file: %d", code)
	}
}

// TestStorageRefusesUnsafeFiles: a credential file or directory with wider
// permissions, or a symlink in its place, is refused, never written through.
func TestStorageRefusesUnsafeFiles(t *testing.T) {
	t.Parallel()

	key := scopedKey("u")

	for _, tc := range []struct {
		name    string
		prepare func(f *fixture)
		want    string
	}{
		{"group-readable file", func(f *fixture) {
			f.mkdirMode(".config/hep/credentials", 0o700)
			f.writeMode(".config/hep/credentials/todo-qa.hepinfra.dev.secret", "old", 0o644)
		}, "must be a regular mode-0600 file"},
		{"symlink", func(f *fixture) {
			f.mkdirMode(".config/hep/credentials", 0o700)
			f.writeMode("elsewhere", "old", 0o600)

			if err := os.Symlink(f.path("elsewhere"), f.path(".config/hep/credentials/todo-qa.hepinfra.dev.secret")); err != nil {
				t.Fatal(err)
			}
		}, "must be a regular mode-0600 file"},
		{"open directory", func(f *fixture) {
			f.mkdirMode(".config/hep/credentials", 0o755)
		}, "must be a private real directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.keyringDown = true
			tc.prepare(f)

			_, stderr, code := f.run(key+"\n", "key", "store", "todo", "--key-stdin")
			if code != int(exit.Blocked) || !strings.Contains(stderr, tc.want) ||
				strings.Contains(stderr, "allow-file-storage") || strings.Contains(stderr, key) {
				t.Errorf("key store = %d, %q; want %d naming %q", code, stderr, exit.Blocked, tc.want)
			}

			if body, err := os.ReadFile(f.path("elsewhere")); err == nil && string(body) != "old" {
				t.Error("the key was written through the symlink")
			}

			if body, err := os.ReadFile(f.path(".config/hep/credentials/todo-qa.hepinfra.dev.secret")); err == nil &&
				string(body) == key {
				t.Error("the key was written into an unsafe place")
			}
		})
	}
}

// TestStorageWithKeyringWritesNoFile: with a working OS credential store,
// nothing goes to a file and nothing is announced.
func TestStorageWithKeyringWritesNoFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr := f.login()

	_, keyErr, code := f.run(scopedKey("k")+"\n", "key", "store", "todo", "--key-stdin")
	if code != 0 || strings.Contains(stderr+keyErr, "credential store is unavailable") {
		t.Fatalf("with a keyring: %d, %q %q", code, stderr, keyErr)
	}

	for _, dir := range []string{".local/state/hep/session/credentials", ".config/hep/credentials"} {
		matches, err := filepath.Glob(filepath.Join(f.path(dir), "*.secret"))
		if err != nil || len(matches) != 0 {
			t.Errorf("secrets went to files beside a working keyring: %v", matches)
		}
	}
}

func (f *fixture) mkdirMode(rel string, mode os.FileMode) {
	f.t.Helper()

	if err := os.MkdirAll(f.path(rel), 0o700); err != nil {
		f.t.Fatal(err)
	}

	if err := os.Chmod(f.path(rel), mode); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) writeMode(rel, body string, mode os.FileMode) {
	f.t.Helper()

	if err := os.WriteFile(f.path(rel), []byte(body), mode); err != nil {
		f.t.Fatal(err)
	}

	if err := os.Chmod(f.path(rel), mode); err != nil {
		f.t.Fatal(err)
	}
}

// TestChatDeviceSeatWithoutKeyringIsAPrivateFile: the Chat device seat
// falls back to a private file like the sign-in, says so once, and is read
// back from it; with a keyring nothing goes to a file.
func TestChatDeviceSeatWithoutKeyringIsAPrivateFile(t *testing.T) {
	t.Parallel()

	dir := ".local/state/hep/chat-device/credentials"

	for _, keyring := range []bool{false, true} {
		f := newChatChooserFixture(t)
		home := f.env.AccountHome

		if !keyring {
			f.env.Keyring = downRing{}
		}

		out := f.run(exit.OK, "", "device", "join", "--omp-session", ompJoinOwner)
		seat := filepath.Join(home, dir, "session-chat-device-qa.hepinfra.dev.secret")
		notice := fileNotice("the Chat device seat", filepath.Join(home, dir))
		_, err := os.Lstat(seat)

		switch {
		case keyring && (err == nil || strings.Contains(out, "credential store is unavailable")):
			t.Errorf("a seat went to a file beside a working keyring: %s", out)
		case !keyring && (err != nil || strings.Count(out, notice) != 1):
			t.Errorf("join without a keyring = %v, %s; want the seat in a file and %q once", err, out, notice)
		}

		if !keyring {
			if info, err := os.Lstat(seat); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("the seat file is not private: %v", err)
			}
		}

		f.run(exit.OK, "", "device", "status", "--omp-session", ompJoinOwner)
	}
}

// TestChatDeviceSeatInALockedKeyring: a seat kept in the OS credential store
// (its marker in place) is never taken for none while that store is locked:
// join, disconnect and status refuse before any request and write no file.
func TestChatDeviceSeatInALockedKeyring(t *testing.T) {
	t.Parallel()

	f := newChatChooserFixture(t)
	f.run(exit.OK, "", "device", "join", "--omp-session", ompJoinOwner)

	f.env.Keyring = downRing{}
	f.calls = nil

	for _, args := range [][]string{
		{"device", "join", "--omp-session", ompJoinOwner},
		{"device", "disconnect"},
		{"device", "status"},
	} {
		f.run(exit.Blocked, "", args...)
	}

	seat := filepath.Join(
		f.env.AccountHome,
		".local/state/hep/chat-device/credentials/session-chat-device-qa.hepinfra.dev.secret",
	)
	if _, err := os.Lstat(seat); err == nil || len(f.calls) != 0 {
		t.Fatalf("a locked seat was replaced or reached Accounts: %v", f.calls)
	}
}

// TestChatDeviceStatusWithoutKeyringOrSeat: with no OS credential store and
// no seat, status says there is no enrollment.
func TestChatDeviceStatusWithoutKeyringOrSeat(t *testing.T) {
	t.Parallel()

	f := newChatChooserFixture(t)
	f.env.Keyring = downRing{}

	if out := f.run(exit.Auth, "", "device", "status"); !strings.Contains(out, "no local Chat device enrollment") {
		t.Fatalf("status = %s", out)
	}
}

// TestChatDeviceSaveFailuresNameTheirCause: when the seat's private file
// cannot be written, the receipt of a resumed join and the revocation
// receipt of a disconnect fail with the cause, not advice about a keyring.
func TestChatDeviceSaveFailuresNameTheirCause(t *testing.T) {
	t.Parallel()

	join := []string{"device", "join", "--omp-session", ompJoinOwner}
	locked := func(f *chatChooserFixture) func() {
		dir := filepath.Join(f.env.AccountHome, ".local/state/hep/chat-device/credentials")
		if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: a directory hep cannot write.
			t.Fatal(err)
		}

		return func() {
			if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a private directory again.
				t.Error(err)
			}
		}
	}
	refused := func(name, out string) {
		t.Helper()

		if !strings.Contains(out, "permission denied") || strings.Contains(out, "unlock the OS credential store") {
			t.Errorf("%s: %s; want the cause, no keyring advice", name, out)
		}
	}

	// A join left pending (another seat answered) resumes into its receipt.
	f := newChatChooserFixture(t)
	f.env.Keyring = downRing{}
	f.currentSeat = strings.Replace(chooserSeatJSON, chooserSeat, ompOtherSession, 1)
	f.run(exit.Auth, "", join...)
	f.currentSeat = chooserSeatJSON
	unlock := locked(f)
	refused("receipt", f.run(exit.Blocked, "", join...))
	unlock()

	f = newChatChooserFixture(t)
	f.env.Keyring = downRing{}
	f.run(exit.OK, "", join...)
	unlock = locked(f)
	refused("revocation receipt", f.run(exit.Blocked, "", "device", "disconnect"))
	unlock()
}
