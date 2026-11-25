package gateway

import (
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

// errHarnessLockStale is a lock nobody refreshes: hep never breaks it, as
// it cannot tell a crashed holder from a stalled one.
var errHarnessLockStale = exit.New(exit.Conflict,
	"Claude Code's configuration lock has not been refreshed for 10 s; nothing was written. Quit Claude Code, "+
		"remove that empty .lock directory, and re-run the command")

// errHarnessLockLost is hep's lock changed by someone else before hep wrote.
var errHarnessLockLost = exit.New(exit.Conflict,
	"Claude Code's configuration lock was taken from hep; nothing was written to it. Re-run the command")

// errLockRelease is a change that landed, but whose harness lock hep could
// not remove: the write counts, and the error says what is left behind.
var errLockRelease = errors.New("the change was written, but releasing Claude Code's lock failed")

// errHarnessLockExpired is hep's own lock gone stale: hep did not renew it
// within the stale time, so Claude Code may already count it as abandoned.
var errHarnessLockExpired = exit.New(exit.Conflict,
	"hep could not keep Claude Code's configuration lock fresh; nothing was written to it. Re-run the command")

// harnessLock is a held lock directory: the one hep created, known by its
// identity and the mtime hep last gave it. The refresher renews the mtime
// until release; seq is odd while it does, so a check never reads a
// half-done refresh. renewed is when the lease last started, so a check
// refuses a lease that lapsed; the refresher latches what ended it.
type harnessLock struct {
	created fs.FileInfo
	stop    chan struct{}
	done    chan struct{}
	renewed atomic.Pointer[time.Time]
	path    string
	mtime   atomic.Int64 // UnixNano of the mtime hep last set
	seq     atomic.Uint64
	latched atomic.Int32 // the lockStatus that ended the refresher; lockHeld until then
}

// takeHarnessLock takes the lock a harness writes path under, if it has
// one (nil otherwise); path's directory must exist. A held lock is waited
// for; a stale one is refused, never broken.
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
			return nil, fmt.Errorf("%s: %w", lock, errHarnessLockStale)
		}

		if time.Now().After(deadline) {
			return nil, errHarnessLocked
		}

		<-time.After(harnessLockPoll)
	}
}

// holdHarnessLock records the lock directory hep just created and keeps it
// fresh until it is released.
func holdHarnessLock(lock string) (*harnessLock, error) {
	info, err := os.Stat(lock)
	if err != nil {
		return nil, errors.Join(err, os.Remove(lock))
	}

	now := time.Now()
	held := &harnessLock{
		created: info, path: lock, stop: make(chan struct{}), done: make(chan struct{}),
	}
	held.mtime.Store(info.ModTime().UnixNano())
	held.renewed.Store(&now)

	go held.refresh()

	return held, nil
}

// lockStatus is what a check finds: the lock still hep's with a fresh lease,
// someone else's (or gone), or hep's with a lease that lapsed.
type lockStatus int32

const (
	lockHeld lockStatus = iota
	lockLost
	lockExpired
)

func (s lockStatus) err() error {
	switch s {
	case lockLost:
		return errHarnessLockLost
	case lockExpired:
		return errHarnessLockExpired
	}

	return nil
}

// refresh renews the lock's mtime every harnessLockRefresh, so the harness
// never takes it for abandoned, while hep still owns it with a fresh lease.
// The first round that finds it otherwise, or fails, is latched and ends the
// refreshes: a lapsed lease is never renewed.
func (l *harnessLock) refresh() {
	defer close(l.done)

	ticker := time.NewTicker(harnessLockRefresh)
	defer ticker.Stop()

	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			status := l.status()
			if status == lockHeld && !l.touch() {
				status = lockLost
			}

			if status != lockHeld {
				l.latched.Store(int32(status))

				return
			}
		}
	}
}

// touch sets the lock's mtime to now and records it, inside an odd seq.
func (l *harnessLock) touch() bool {
	l.seq.Add(1)
	defer l.seq.Add(1)

	now := time.Now()
	if os.Chtimes(l.path, now, now) != nil {
		return false
	}

	info, err := os.Stat(l.path)
	if err != nil {
		return false
	}

	l.mtime.Store(info.ModTime().UnixNano())
	l.renewed.Store(&now)

	return true
}

// status reads, in one view no refresh is half-way through, whether the lock
// directory is still the one hep created with the mtime hep last gave it, and
// whether its lease is fresh: renewed within the stale time, and with an
// on-disk mtime within it by the wall clock, which is how proper-lockfile
// judges it. A read that never settles counts as lost.
func (l *harnessLock) status() lockStatus {
	for range 1000 {
		before := l.seq.Load()
		if before%2 == 1 {
			<-time.After(time.Millisecond)

			continue
		}

		info, err := os.Stat(l.path)
		mine := err == nil && os.SameFile(info, l.created) && info.ModTime().UnixNano() == l.mtime.Load()
		fresh := mine && time.Since(*l.renewed.Load()) <= harnessLockStale &&
			time.Since(info.ModTime()) < harnessLockStale

		if l.seq.Load() != before {
			continue
		}

		switch {
		case !mine:
			return lockLost
		case !fresh:
			return lockExpired
		}

		return lockHeld
	}

	return lockLost
}

// check confirms that hep still holds the lock with a fresh lease and no
// latched failure; the caller writes right after it.
func (l *harnessLock) check() error {
	if l == nil {
		return nil
	}

	if latched := lockStatus(l.latched.Load()); latched != lockHeld {
		return latched.err()
	}

	return l.status().err()
}

// release ends the refresher and removes the lock if it is still hep's; one
// taken by someone else is theirs and stays.
func (l *harnessLock) release() error {
	if l == nil {
		return nil
	}

	close(l.stop)
	<-l.done

	// An expired lease is still hep's directory to remove; a lost one is not.
	if l.status() == lockLost {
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
