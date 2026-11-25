package gateway

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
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
	harnessLockStale   = 10 * time.Second
	harnessLockWait    = 10 * time.Second
	harnessLockPoll    = 50 * time.Millisecond
	harnessLockRefresh = 5 * time.Second
)

// errHarnessLocked is a lock the harness kept for longer than hep waits.
var errHarnessLocked = exit.New(exit.Conflict,
	"Claude Code kept its configuration locked; nothing was written to it. Re-run the command")

// errHarnessLockLost is hep's lock taken over (as stale) before hep wrote.
var errHarnessLockLost = exit.New(exit.Conflict,
	"Claude Code took over its configuration lock from hep; nothing was written to it. Re-run the command")

// errLockRelease is a change that landed, but whose harness lock hep could
// not remove: the write counts, and the error says what is left behind.
var errLockRelease = errors.New("the change was written, but releasing Claude Code's lock failed")

// harnessLock is a held lock directory: the one hep created, known by its
// identity and the mtime hep last gave it.
type harnessLock struct {
	created fs.FileInfo
	stop    chan struct{}
	done    chan struct{}
	path    string
	mtime   atomic.Int64 // UnixNano of the mtime hep last set
	stopped atomic.Bool
}

// takeHarnessLock takes the lock a harness writes path under, if it has
// one (nil otherwise); path's directory must exist. A lock not refreshed
// for harnessLockStale is taken over, as proper-lockfile does.
func takeHarnessLock(path string) (*harnessLock, error) {
	if filepath.Base(path) != ".claude.json" {
		return nil, nil
	}

	lock := path + ".lock"
	deadline := time.Now().Add(harnessLockWait)

	for {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			return holdHarnessLock(lock)
		}

		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}

		if info, statErr := os.Stat(lock); statErr == nil && time.Since(info.ModTime()) > harnessLockStale {
			if _, err = breakStaleLock(lock, info); err != nil {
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

// breakStaleLock moves the stale lock (as stat found it) aside under a name
// only this process knows, then removes it; moved reports that this call did.
// Of several processes breaking it at once only one rename succeeds; the
// others find it gone and race for a new lock. One whose rename caught a
// fresh lock instead (taken between its stat and its rename) puts it back.
func breakStaleLock(lock string, stale fs.FileInfo) (moved bool, err error) {
	aside := lock + ".stale-" + rand.Text()

	if err = os.Rename(lock, aside); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}

		return false, err
	}

	if info, statErr := os.Stat(aside); statErr == nil &&
		(!os.SameFile(info, stale) || !info.ModTime().Equal(stale.ModTime())) {
		if _, statErr = os.Lstat(lock); errors.Is(statErr, fs.ErrNotExist) && os.Rename(aside, lock) == nil {
			return false, nil
		}
	}

	return true, os.RemoveAll(aside)
}

// holdHarnessLock records the lock directory hep just created and keeps it
// fresh until it is checked or released.
func holdHarnessLock(lock string) (*harnessLock, error) {
	info, err := os.Stat(lock)
	if err != nil {
		return nil, errors.Join(err, os.Remove(lock))
	}

	held := &harnessLock{
		created: info, path: lock, stop: make(chan struct{}), done: make(chan struct{}),
	}
	held.mtime.Store(info.ModTime().UnixNano())

	go held.refresh()

	return held, nil
}

// refresh renews the lock's mtime every harnessLockRefresh, so the harness
// never takes it for abandoned, while hep still owns it.
func (l *harnessLock) refresh() {
	defer close(l.done)

	ticker := time.NewTicker(harnessLockRefresh)
	defer ticker.Stop()

	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			if !l.owned() {
				return
			}

			now := time.Now()
			if os.Chtimes(l.path, now, now) != nil {
				return
			}

			info, err := os.Stat(l.path)
			if err != nil {
				return
			}

			l.mtime.Store(info.ModTime().UnixNano())
		}
	}
}

// owned reports whether the lock directory is still the one hep created,
// with the mtime hep last gave it.
func (l *harnessLock) owned() bool {
	info, err := os.Stat(l.path)

	return err == nil && os.SameFile(info, l.created) && info.ModTime().UnixNano() == l.mtime.Load()
}

// stopRefresh ends the refresher and waits for it, so the mtime no longer
// changes under a check.
func (l *harnessLock) stopRefresh() {
	if l.stopped.CompareAndSwap(false, true) {
		close(l.stop)
	}

	<-l.done
}

// check confirms, right before the write, that hep still holds the lock.
// The refresher stops first: what follows is one quick write and the
// release.
func (l *harnessLock) check() error {
	if l == nil {
		return nil
	}

	l.stopRefresh()

	if !l.owned() {
		return errHarnessLockLost
	}

	return nil
}

// release removes the lock if it is still hep's; one taken over is
// someone else's now and stays.
func (l *harnessLock) release() error {
	if l == nil {
		return nil
	}

	l.stopRefresh()

	if !l.owned() {
		return nil
	}

	if err := os.Remove(l.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: remove %s: %w", errLockRelease, l.path, err)
	}

	return nil
}

// lockHarness takes a harness lock for applyOne; tests wrap it to act
// while hep holds the lock.
var lockHarness = takeHarnessLock
