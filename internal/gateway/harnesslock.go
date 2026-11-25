package gateway

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Claude Code writes its user state file (.claude.json) only while it holds
// a proper-lockfile lock: the directory `<file>.lock`, whose mtime its
// holder refreshes every 5 s and which counts as stale (abandoned) after
// 10 s. Under that lock it re-reads the file before writing, so hep taking
// the same lock around its own re-read and write means neither overwrites
// the other.
var (
	harnessLockStale = 10 * time.Second
	harnessLockWait  = 10 * time.Second
	harnessLockPoll  = 50 * time.Millisecond
)

// errHarnessLocked is a lock the harness kept for longer than hep waits.
var errHarnessLocked = exit.New(exit.Conflict,
	"Claude Code kept its configuration locked; nothing was written to it. Re-run the command")

// harnessLock takes the lock a harness writes path under, if it has one,
// and returns its release.
func harnessLock(path string) (func() error, error) {
	none := func() error { return nil }

	if filepath.Base(path) != ".claude.json" {
		return none, nil
	}

	lock := path + ".lock"
	deadline := time.Now().Add(harnessLockWait)

	for {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			return func() error { return os.Remove(lock) }, nil
		}

		if !errors.Is(err, fs.ErrExist) {
			// No directory to lock in yet: nobody else writes the file.
			if errors.Is(err, fs.ErrNotExist) {
				return none, nil
			}

			return nil, err
		}

		// An abandoned lock is removed, as proper-lockfile does.
		if info, statErr := os.Stat(lock); statErr == nil && time.Since(info.ModTime()) > harnessLockStale {
			if err = os.Remove(lock); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}

			continue
		}

		if time.Now().After(deadline) {
			return nil, errHarnessLocked
		}

		<-time.After(harnessLockPoll)
	}
}
