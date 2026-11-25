package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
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
