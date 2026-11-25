package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// claudeChange plans adding one MCP server to a .claude.json holding
// original, and returns the file and the change.
func claudeChange(t *testing.T, original string) (string, *Change) {
	t.Helper()

	file := filepath.Join(t.TempDir(), ".claude.json")
	if err := os.WriteFile(file, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := planInstall(nil, []Item{{
		File: file, Kind: KindJSON, Path: []string{"mcpServers", "hepm-qa"}, Value: []byte(`{"type":"stdio"}`),
		Mode: 0o600,
	}}, false)
	if err != nil || len(out.changes) != 1 {
		t.Fatalf("plan = %v, %d changes", err, len(out.changes))
	}

	return file, out.changes[0]
}

func readText(t *testing.T, file string) string {
	t.Helper()

	body, err := os.ReadFile(file) //nolint:gosec // A test's temporary file.
	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

// shortLockWait makes hep give up on a held lock after wait.
func shortLockWait(t *testing.T, wait time.Duration) {
	t.Helper()

	harnessLockWait, harnessLockPoll = wait, 5*time.Millisecond

	t.Cleanup(func() { harnessLockWait, harnessLockPoll = 10*time.Second, 50*time.Millisecond })
}

// TestClaudeLockWaitsForClaudeCode: while Claude Code holds its config lock
// hep writes nothing; when Claude Code wrote the file meanwhile, hep's
// write is refused instead of overwriting it.
func TestClaudeLockWaitsForClaudeCode(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	shortLockWait(t, 5*time.Second)

	file, change := claudeChange(t, `{"numStartups": 1}`)

	if err := os.Mkdir(file+".lock", 0o700); err != nil {
		t.Fatal(err)
	}

	theirs := `{"numStartups": 2}`
	done := make(chan error, 1)

	go func() {
		<-time.After(200 * time.Millisecond)

		err := os.WriteFile(file, []byte(theirs), 0o600)
		if err == nil {
			err = os.Remove(file + ".lock")
		}

		done <- err
	}()

	if _, err := applyOne(change, ""); !errors.Is(err, errStale) {
		t.Fatalf("apply while Claude Code wrote under its lock = %v", err)
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if got := readText(t, file); got != theirs {
		t.Fatalf("Claude Code's write was overwritten: %s", got)
	}

	if _, err := os.Stat(file + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hep left the lock behind: %v", err)
	}
}

// TestClaudeLockHeldRefuses: a lock Claude Code keeps refreshed is never
// broken; hep gives up and writes nothing.
func TestClaudeLockHeldRefuses(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	shortLockWait(t, 100*time.Millisecond)

	original := `{"numStartups": 1}`
	file, change := claudeChange(t, original)

	if err := os.Mkdir(file+".lock", 0o700); err != nil {
		t.Fatal(err)
	}

	if _, err := applyOne(change, ""); !errors.Is(err, errHarnessLocked) {
		t.Fatalf("apply under a held lock = %v", err)
	}

	if got := readText(t, file); got != original {
		t.Fatalf("hep wrote under Claude Code's lock: %s", got)
	}

	if _, err := os.Stat(file + ".lock"); err != nil {
		t.Fatalf("hep removed Claude Code's lock: %v", err)
	}
}

// TestClaudeLockStaleIsTaken: an abandoned lock (not refreshed for longer
// than proper-lockfile's stale time) is removed, as Claude Code does, and
// hep writes and releases its own.
func TestClaudeLockStaleIsTaken(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	shortLockWait(t, 100*time.Millisecond)

	file, change := claudeChange(t, `{"numStartups": 1}`)

	if err := os.Mkdir(file+".lock", 0o700); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(file+".lock", old, old); err != nil {
		t.Fatal(err)
	}

	if _, err := applyOne(change, ""); err != nil {
		t.Fatalf("apply over a stale lock = %v", err)
	}

	if got := readText(t, file); got == `{"numStartups": 1}` {
		t.Fatal("hep did not write")
	}

	if _, err := os.Stat(file + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hep left its lock behind: %v", err)
	}
}

// newClaudeChange plans adding one MCP server to a .claude.json that does
// not exist yet, in dir.
func newClaudeChange(t *testing.T, dir string) (string, *planned) {
	t.Helper()

	file := filepath.Join(dir, ".claude.json")

	out, err := planInstall(nil, []Item{{
		File: file, Kind: KindJSON, Path: []string{"mcpServers", "hepm-qa"}, Value: []byte(`{"type":"stdio"}`),
		Mode: 0o600,
	}}, false)
	if err != nil || len(out.changes) != 1 {
		t.Fatalf("plan = %v", err)
	}

	return file, out
}

// wrapLock runs during while hep holds the lock applyOne takes.
func wrapLock(t *testing.T, during func(*harnessLock)) {
	t.Helper()

	lockHarness = func(path string) (*harnessLock, error) {
		lock, err := takeHarnessLock(path)
		if err == nil && lock != nil {
			during(lock)
		}

		return lock, err
	}

	t.Cleanup(func() { lockHarness = takeHarnessLock })
}

// TestClaudeLockTakenInANewDirectory: when the file's directory does not
// exist yet hep creates it first, so the write still happens under the lock.
func TestClaudeLockTakenInANewDirectory(t *testing.T) { //nolint:paralleltest // Replaces lockHarness.
	file, out := newClaudeChange(t, filepath.Join(t.TempDir(), "config", "claude"))

	held := false

	wrapLock(t, func(lock *harnessLock) {
		_, err := os.Stat(lock.path)
		held = err == nil
	})

	if _, err := applyOne(out.changes[0], ""); err != nil {
		t.Fatalf("apply = %v", err)
	}

	if !held || !strings.Contains(readText(t, file), "hepm-qa") {
		t.Fatalf("held the lock: %v; wrote: %s", held, readText(t, file))
	}

	if _, err := os.Stat(file + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hep left its lock behind: %v", err)
	}
}

// TestClaudeLockFailurePrunesNewDirectories: a write that does not land
// leaves none of the directories hep created for it.
func TestClaudeLockFailurePrunesNewDirectories(t *testing.T) { //nolint:paralleltest // Replaces lockHarness.
	base := t.TempDir()
	_, out := newClaudeChange(t, filepath.Join(base, "config", "claude"))

	lockHarness = func(string) (*harnessLock, error) { return nil, errHarnessLocked }

	t.Cleanup(func() { lockHarness = takeHarnessLock })

	if _, err := applyOne(out.changes[0], ""); !errors.Is(err, errHarnessLocked) {
		t.Fatalf("apply = %v", err)
	}

	if _, err := os.Stat(filepath.Join(base, "config")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the directories hep created stayed: %v", err)
	}
}

// TestClaudeLockLostRefuses: a lock taken over before hep writes (its mtime
// is no longer the one hep set) refuses the write and is not removed.
func TestClaudeLockLostRefuses(t *testing.T) { //nolint:paralleltest // Replaces lockHarness.
	original := `{"numStartups": 1}`
	file, change := claudeChange(t, original)

	wrapLock(t, func(lock *harnessLock) {
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(lock.path, later, later); err != nil {
			t.Error(err)
		}
	})

	if _, err := applyOne(change, ""); !errors.Is(err, errHarnessLockLost) || exit.CodeOf(err) != exit.Conflict {
		t.Fatalf("apply after losing the lock = %v", err)
	}

	if got := readText(t, file); got != original {
		t.Fatalf("hep wrote without the lock: %s", got)
	}

	if _, err := os.Stat(file + ".lock"); err != nil {
		t.Fatalf("hep removed a lock that is no longer its own: %v", err)
	}
}

// TestClaudeLockRefreshed: while hep holds the lock it keeps its mtime fresh,
// and stops once the lock is someone else's.
func TestClaudeLockRefreshed(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	harnessLockRefresh = 10 * time.Millisecond

	t.Cleanup(func() { harnessLockRefresh = 5 * time.Second })

	file := filepath.Join(t.TempDir(), ".claude.json")

	lock, err := takeHarnessLock(file)
	if err != nil || lock == nil {
		t.Fatalf("take = %v", err)
	}

	first := lock.mtime.Load()
	old := time.Unix(0, first).Add(-time.Hour)

	// Back-date it as hep's own last refresh: a refresh must move it on.
	if err = os.Chtimes(lock.path, old, old); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(lock.path)
	if err != nil {
		t.Fatal(err)
	}

	lock.mtime.Store(info.ModTime().UnixNano())

	deadline := time.Now().Add(5 * time.Second)
	for lock.mtime.Load() == info.ModTime().UnixNano() && time.Now().Before(deadline) {
		<-time.After(5 * time.Millisecond)
	}

	if err = lock.check(); err != nil {
		t.Fatalf("check after refreshes = %v", err)
	}

	if info, err = os.Stat(lock.path); err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("the lock was not refreshed: %v, %v", err, info.ModTime())
	}

	if err = lock.release(); err != nil {
		t.Fatal(err)
	}

	if _, err = os.Stat(lock.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release left the lock: %v", err)
	}
}

// TestClaudeStaleLockHasOneBreaker: of several processes breaking one stale
// lock at once, exactly one moves it; nothing is left aside.
func TestClaudeStaleLockHasOneBreaker(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock := filepath.Join(dir, ".claude.json.lock")

	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}

	stale, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}

	var (
		moved atomic.Int64
		wg    sync.WaitGroup
	)

	start := make(chan struct{})

	for range 8 {
		wg.Go(func() {
			<-start

			ok, err := breakStaleLock(lock, stale)
			if err != nil {
				t.Error(err)
			}

			if ok {
				moved.Add(1)
			}
		})
	}

	close(start)
	wg.Wait()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	if moved.Load() != 1 || len(entries) != 0 {
		t.Fatalf("moved by %d; left %d entries", moved.Load(), len(entries))
	}
}

// TestClaudeStaleBreakRestoresAFreshLock: a breaker whose rename caught a
// lock taken since its stat puts that lock back, untouched.
func TestClaudeStaleBreakRestoresAFreshLock(t *testing.T) {
	t.Parallel()

	lock := filepath.Join(t.TempDir(), ".claude.json.lock")

	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	stale, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}

	// The stale lock went and a fresh one took its place.
	if err = os.Remove(lock); err != nil {
		t.Fatal(err)
	}

	if err = os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}

	fresh := time.Now().Add(time.Second)
	if err = os.Chtimes(lock, fresh, fresh); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}

	if moved, err := breakStaleLock(lock, stale); moved || err != nil {
		t.Fatalf("break = %v, %v", moved, err)
	}

	after, err := os.Stat(lock)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the fresh lock was not put back as it was: %v", err)
	}
}

// TestClaudeLockReleaseFailureCountsAsWritten: when hep cannot remove its
// lock after the write landed, the manifest records the write (not
// pending, not abandoned) and the command reports the lock.
func TestClaudeLockReleaseFailureCountsAsWritten(t *testing.T) { //nolint:paralleltest // Replaces lockHarness.
	file, out := newClaudeChange(t, t.TempDir())

	// A file inside the lock directory makes its removal fail; the mtime it
	// changed is put back so the lock is still hep's for the write.
	wrapLock(t, func(lock *harnessLock) {
		if err := os.WriteFile(filepath.Join(lock.path, "pin"), nil, 0o600); err != nil {
			t.Error(err)
		}

		mtime := time.Unix(0, lock.mtime.Load())
		if err := os.Chtimes(lock.path, mtime, mtime); err != nil {
			t.Error(err)
		}
	})

	dir := filepath.Join(t.TempDir(), "hep")
	install := &Install{Product: "hepm", Harness: "claude-code", Env: "qa", Files: map[string]*FileRecord{}}
	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{"hepm/qa/claude-code": install}}

	if err := manifest.applyChanges(dir, install, out.changes, time.Now()); err != nil {
		t.Fatalf("apply = %v", err)
	}

	if !strings.Contains(readText(t, file), "hepm-qa") {
		t.Fatal("the write did not land")
	}

	record := install.Files[file]
	if record == nil || record.Pending != nil || record.Written == "" {
		t.Fatalf("the landed write is not recorded as written: %+v", record)
	}

	if err := manifest.releaseErr(); !errors.Is(err, errLockRelease) || !strings.Contains(err.Error(), file) {
		t.Fatalf("release error = %v", err)
	}
}
