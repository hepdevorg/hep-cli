package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// TestClaudeLockStaleRefuses: a lock nobody refreshes is never broken (hep
// cannot tell a crashed Claude Code from a stalled one): hep writes nothing
// and says how to clear it.
func TestClaudeLockStaleRefuses(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	shortLockWait(t, 100*time.Millisecond)

	original := `{"numStartups": 1}`
	file, change := claudeChange(t, original)

	if err := os.Mkdir(file+".lock", 0o700); err != nil {
		t.Fatal(err)
	}

	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(file+".lock", old, old); err != nil {
		t.Fatal(err)
	}

	_, err := applyOne(change, "")
	if !errors.Is(err, errHarnessLockStale) || exit.CodeOf(err) != exit.Conflict ||
		!strings.Contains(err.Error(), file+".lock") || !strings.Contains(err.Error(), "Quit Claude Code") {
		t.Fatalf("apply over a stale lock = %v", err)
	}

	if got := readText(t, file); got != original {
		t.Fatalf("hep wrote over a stale lock: %s", got)
	}

	info, err := os.Stat(file + ".lock")
	if err != nil || !info.ModTime().Equal(old) {
		t.Fatalf("hep touched the stale lock: %v", err)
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

// TestClaudeLockLostRefuses: a lock that is no longer the one hep made (its
// mtime moved) refuses the write right before the rename, leaves no
// temporary file, and is not removed.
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

	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil || len(entries) != 2 {
		t.Fatalf("left %d entries beside the file and its lock: %v", len(entries), err)
	}
}

// TestWriteFileChecksBeforeRename: a refusal right before the rename leaves
// the file as it was and no temporary file.
func TestWriteFileChecksBeforeRename(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	refused := errors.New("refused")

	if err := writeFile(file, []byte(`{"a":1}`), 0o600, func() error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("write = %v", err)
	}

	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil || len(entries) != 1 || readText(t, file) != "{}" {
		t.Fatalf("the refused write changed the directory: %d entries, %v", len(entries), err)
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
	old := time.Unix(0, first).Add(-2 * time.Second)

	// Back-date it (within the stale time) as hep's own last refresh: a
	// refresh must move it on.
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

	// A check does not stop the refresher: the lock stays fresh through
	// the write that follows it.
	if err = lock.check(); err != nil {
		t.Fatalf("check after refreshes = %v", err)
	}

	checked := lock.mtime.Load()

	for lock.mtime.Load() == checked && time.Now().Before(deadline) {
		<-time.After(5 * time.Millisecond)
	}

	if lock.mtime.Load() == checked {
		t.Fatal("the refresher stopped at the check")
	}

	if err = lock.check(); err != nil {
		t.Fatalf("check while refreshing = %v", err)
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

// TestClaudeLockMtimeJudgedByWallClock: a lock whose mtime is older than the
// stale time by the wall clock is no longer trusted, even if hep's own lease
// clock says it renewed recently: Claude Code judges it by that mtime.
func TestClaudeLockMtimeJudgedByWallClock(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	harnessLockRefresh = time.Hour

	t.Cleanup(func() { harnessLockRefresh = 5 * time.Second })

	lock, err := takeHarnessLock(filepath.Join(t.TempDir(), ".claude.json"))
	if err != nil || lock == nil {
		t.Fatalf("take = %v", err)
	}

	// As if the wall clock jumped: the mtime hep set reads a minute old.
	old := time.Now().Add(-time.Minute)
	if err = os.Chtimes(lock.path, old, old); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(lock.path)
	if err != nil {
		t.Fatal(err)
	}

	lock.mtime.Store(info.ModTime().UnixNano())

	if err = lock.check(); !errors.Is(err, errHarnessLockExpired) {
		t.Fatalf("check of a lock stale by its mtime = %v", err)
	}

	if err = lock.release(); err != nil {
		t.Fatal(err)
	}
}

// TestClaudeLockCheckDuringRefreshes: checks racing the refresher never
// report a lock hep still holds as lost.
func TestClaudeLockCheckDuringRefreshes(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	harnessLockRefresh = time.Millisecond

	t.Cleanup(func() { harnessLockRefresh = 5 * time.Second })

	lock, err := takeHarnessLock(filepath.Join(t.TempDir(), ".claude.json"))
	if err != nil || lock == nil {
		t.Fatalf("take = %v", err)
	}

	for range 500 {
		if err = lock.check(); err != nil {
			t.Fatalf("check while refreshing = %v", err)
		}
	}

	if err = lock.release(); err != nil {
		t.Fatal(err)
	}
}

// TestClaudeLockLapsedLeaseRefuses: a lock hep has not renewed within the
// stale time (the refresher stalled) is no longer trusted for a write.
func TestClaudeLockLapsedLeaseRefuses(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	harnessLockRefresh, harnessLockStale = time.Hour, 50*time.Millisecond

	t.Cleanup(func() { harnessLockRefresh, harnessLockStale = 5*time.Second, 10*time.Second })

	lock, err := takeHarnessLock(filepath.Join(t.TempDir(), ".claude.json"))
	if err != nil || lock == nil {
		t.Fatalf("take = %v", err)
	}

	if err = lock.check(); err != nil {
		t.Fatalf("check of a fresh lease = %v", err)
	}

	<-time.After(100 * time.Millisecond)

	if err = lock.check(); !errors.Is(err, errHarnessLockExpired) || exit.CodeOf(err) != exit.Conflict {
		t.Fatalf("check of a lapsed lease = %v", err)
	}

	if err = lock.release(); err != nil {
		t.Fatal(err)
	}
}

// TestClaudeLockFailedRefreshIsLatched: once a refresh finds the lock not
// hep's, later checks fail even if the lock looks like hep's again.
func TestClaudeLockFailedRefreshIsLatched(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	harnessLockRefresh = 5 * time.Millisecond

	t.Cleanup(func() { harnessLockRefresh = 5 * time.Second })

	lock, err := takeHarnessLock(filepath.Join(t.TempDir(), ".claude.json"))
	if err != nil || lock == nil {
		t.Fatalf("take = %v", err)
	}

	// A foreign mtime: the refresher's next round finds the lock not hep's,
	// latches the failure and stops.
	foreign := time.Now().Add(time.Hour)
	if err = os.Chtimes(lock.path, foreign, foreign); err != nil {
		t.Fatal(err)
	}

	select {
	case <-lock.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresher kept going on a foreign lock")
	}

	mine := time.Unix(0, lock.mtime.Load())
	if err = os.Chtimes(lock.path, mine, mine); err != nil {
		t.Fatal(err)
	}

	if lock.status() != lockHeld {
		t.Fatal("the restored lock does not look like hep's")
	}

	if err = lock.check(); !errors.Is(err, errHarnessLockLost) {
		t.Fatalf("check after a failed refresh = %v", err)
	}

	if err = lock.release(); err != nil {
		t.Fatal(err)
	}
}

// TestClaudeLockExpiredLeaseIsNeverRenewed: a refresher that finds the lease
// already lapsed latches that and stops without touching the lock, so a
// check keeps refusing it.
func TestClaudeLockExpiredLeaseIsNeverRenewed(t *testing.T) { //nolint:paralleltest // Replaces the lock timing.
	harnessLockRefresh, harnessLockStale = 30*time.Millisecond, 10*time.Millisecond

	t.Cleanup(func() { harnessLockRefresh, harnessLockStale = 5*time.Second, 10*time.Second })

	lock, err := takeHarnessLock(filepath.Join(t.TempDir(), ".claude.json"))
	if err != nil || lock == nil {
		t.Fatalf("take = %v", err)
	}

	taken := lock.mtime.Load()

	select {
	case <-lock.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresher kept going on a lapsed lease")
	}

	if lock.mtime.Load() != taken || lockStatus(lock.latched.Load()) != lockExpired {
		t.Fatalf("the lapsed lease was renewed, or not latched (%d)", lock.latched.Load())
	}

	// Even with the stale time back, the latched expiry stands.
	harnessLockStale = 10 * time.Second

	if err = lock.check(); !errors.Is(err, errHarnessLockExpired) {
		t.Fatalf("check after a lapsed lease = %v", err)
	}

	if err = lock.release(); err != nil {
		t.Fatal(err)
	}

	if _, err = os.Stat(lock.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("release left hep's expired lock: %v", err)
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
