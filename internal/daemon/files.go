// Package daemon keeps one background process of a person's running, apart from
// the terminal that started it: its lock, PID file, log and private socket, how
// it is started, and how it is stopped without ever signalling another process.
package daemon

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Place is where a daemon called Name keeps its files.
type Place struct {
	// Dir is private to the person: <Name>.pid, <Name>.log and <Name>.sock.
	Dir  string
	Name string
}

// PIDFile is the file that names the daemon's process.
func (p Place) PIDFile() string { return filepath.Join(p.Dir, p.Name+".pid") }

// Log is the path of the daemon's log.
func (p Place) Log() string { return filepath.Join(p.Dir, p.Name+".log") }

// make creates Dir, or refuses one that others can change.
func (p Place) make() error {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return err
	}

	return private(p.Dir)
}

// private refuses a directory that is not the person's own, and closes it to
// others.
func private(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}

	if !info.IsDir() || !mine(info) {
		return exit.New(exit.Blocked, dir+" must be a real directory owned by you")
	}

	if info.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, info.Mode().Perm()&0o700)
	}

	return nil
}

func mine(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)

	return ok && int(stat.Uid) == os.Getuid()
}

// ErrHeld is a lock that another process holds.
var ErrHeld = errors.New("another process holds the lock")

// Lock is the held lock of a Place. It is a POSIX record lock on the PID file:
// it ends with the process, however that ends, and the kernel names its holder.
// It would also end when this process closes the file through another
// descriptor, so a holder never opens the PID file again.
type Lock struct {
	place Place
	file  *os.File
	// socket is what Release removes.
	socket string
}

// Take takes the lock, or is ErrHeld. The PID file is empty until Announce.
func (p Place) Take() (*Lock, error) {
	if err := p.make(); err != nil {
		return nil, err
	}

	for {
		file, err := os.OpenFile(p.PIDFile(), os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return nil, err
		}

		lock := unix.Flock_t{Type: unix.F_WRLCK, Len: 1}
		if err = unix.FcntlFlock(file.Fd(), unix.F_SETLK, &lock); err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
				err = ErrHeld
			}

			return nil, errors.Join(err, file.Close())
		}

		// The last holder removes the file it holds: this one can be gone.
		held := &Lock{place: p, file: file}
		if held.Mine() {
			return held, errors.Join(file.Truncate(0), file.Chmod(0o600))
		}

		if err = file.Close(); err != nil {
			return nil, err
		}
	}
}

// Mine reports whether the PID file is still the one this lock is on. Someone can
// delete it, and then another process takes a new one.
func (l *Lock) Mine() bool {
	held, err := l.file.Stat()
	if err != nil {
		return false
	}

	named, err := os.Lstat(l.place.PIDFile())

	return err == nil && os.SameFile(held, named)
}

func ignoreMissing(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// Announce writes who holds the lock and where it listens, for people and for
// Find.
func (l *Lock) Announce(socket string, since time.Time) error {
	text := strconv.Itoa(os.Getpid()) + "\n" + socket + "\n" + since.UTC().Format(time.RFC3339) + "\n"

	if err := l.file.Truncate(0); err != nil {
		return err
	}

	_, err := l.file.WriteAt([]byte(text), 0)

	return err
}

// Release removes the socket and the PID file and ends the lock. Those of a
// successor stay.
func (l *Lock) Release() error {
	if !l.Mine() {
		return l.file.Close()
	}

	if l.socket != "" {
		if err := l.place.unlink(l.socket); err != nil {
			return errors.Join(err, l.file.Close())
		}
	}

	return errors.Join(ignoreMissing(os.Remove(l.place.PIDFile())), l.file.Close())
}

// ErrElsewhere is a holder in another container that shares the directory: it can
// be neither named nor signalled from here.
var ErrElsewhere = exit.New(exit.Blocked, "the background process runs in another container, which shares this "+
	"directory; end it there with `hep history shutdown`")

// Elsewhere reports whether the process runs in another container.
func (r *Running) Elsewhere() bool { return r.PID == 0 }

// Running is the process that holds a Place's lock.
type Running struct {
	// PID is 0 when the kernel does not name the holder (Elsewhere).
	PID int
	// Socket is where it listens; "" when the holder is no daemon, or has not
	// said so yet.
	Socket string
	Since  time.Time

	place Place
}

// Find is the process that holds the lock, nil for none. What the PID file says
// counts only when it names the very process the kernel does.
func (p Place) Find() (*Running, error) {
	file, err := os.OpenFile(p.PIDFile(), os.O_RDWR|unix.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil //nolint:nilnil // None runs.
	}

	if err != nil {
		return nil, err
	}

	defer file.Close() //nolint:errcheck // Only read.

	if info, err := file.Stat(); err != nil || !mine(info) {
		return nil, errors.Join(err, exit.New(exit.Blocked, p.PIDFile()+" must be your own"))
	}

	pid, held, err := holder(file)
	if err != nil || !held {
		return nil, err
	}

	r := &Running{PID: pid, place: p}

	body, err := io.ReadAll(io.LimitReader(file, 4<<10))
	if err != nil {
		return nil, err
	}

	if lines := strings.Split(string(body), "\n"); len(lines) >= 3 && lines[0] == strconv.Itoa(pid) {
		r.Socket = lines[1]
		r.Since, _ = time.Parse(time.RFC3339, lines[2]) //nolint:errcheck // For people only.
	}

	return r, nil
}

func holder(file *os.File) (pid int, held bool, err error) {
	lock := unix.Flock_t{Type: unix.F_WRLCK, Len: 1}
	if err = unix.FcntlFlock(file.Fd(), unix.F_GETLK, &lock); err != nil {
		return 0, false, err
	}

	return max(0, int(lock.Pid)), lock.Type != unix.F_UNLCK, nil
}

// signal sends the holder of the lock a signal. The process is pinned first and
// asked for again: a number that went to another process in between is never hit
// where the system can pin one (Linux).
func (r *Running) signal(what os.Signal) error {
	if r.PID <= 1 {
		return ErrElsewhere
	}

	process, err := os.FindProcess(r.PID)
	if err != nil {
		return err
	}

	defer process.Release() //nolint:errcheck // Nothing to undo.

	now, err := r.place.Find()
	if err != nil || now == nil || now.PID != r.PID || now.Socket == "" {
		return err // gone, or not a daemon
	}

	if err = process.Signal(what); errors.Is(err, os.ErrProcessDone) {
		return nil
	}

	return err
}

// Clear removes the log, and the socket a killed daemon left, under the lock.
func (l *Lock) Clear() error {
	path, err := l.place.socket()
	if err == nil {
		err = l.place.unlink(path)
	}

	return errors.Join(err, ignoreMissing(os.Remove(l.place.Log())))
}

// Tidy removes the PID file and the socket a killed daemon left. It leaves those of
// one that runs.
func (p Place) Tidy() error {
	if _, err := os.Lstat(p.PIDFile()); err != nil {
		return ignoreMissing(err)
	}

	lock, err := p.Take()
	if errors.Is(err, ErrHeld) {
		return nil
	}

	if err != nil {
		return err
	}

	path, err := p.socket()
	if err == nil {
		err = p.unlink(path)
	}

	return errors.Join(err, lock.Release())
}

// Gate is held while a process looks for the daemon and starts one, so that many
// commands at once start one. It is a lock of the directory itself and leaves no
// file.
func (p Place) Gate(ctx context.Context, wait time.Duration) (release func(), err error) {
	if err = p.make(); err != nil {
		return nil, err
	}

	dir, err := os.Open(p.Dir)
	if err != nil {
		return nil, err
	}

	err = until(ctx, wait, func() (bool, error) {
		err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, nil
		}

		return err == nil, err
	})
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}

	return func() { dir.Close() }, nil //nolint:errcheck,gosec // Closing ends the lock whatever it reports.
}

// ErrLate is a wait that ended before what it waited for.
var ErrLate = errors.New("it took too long")

// until asks done every few milliseconds, for a command that waits for another
// process; the daemon itself never does.
func until(ctx context.Context, wait time.Duration, done func() (bool, error)) error {
	limit := time.NewTimer(wait)
	defer limit.Stop()

	again := time.NewTicker(5 * time.Millisecond)
	defer again.Stop()

	for {
		if ok, err := done(); ok || err != nil {
			return err
		}

		select {
		case <-again.C:
		case <-limit.C:
			return ErrLate
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
