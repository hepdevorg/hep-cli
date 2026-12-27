package cli_test

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/bytedance/sonic"
	"github.com/ncruces/go-sqlite3"
	"golang.org/x/sys/unix"
)

// lookInside lets the tests read this process's memory, where the system asks
// for that.
func lookInside() { unix.Prctl(unix.PR_SET_PTRACER, unix.PR_SET_PTRACER_ANY, 0, 0, 0) } //nolint:errcheck,gosec // Not every kernel asks.

// historyLocks are the locks SQLite holds at each moment of a connection's life:
// bytes of the database for the whole of it, and of its -shm for the rest
// (https://sqlite.org/walformat.html#wal_locks).
var historyLocks = map[string]unix.Flock_t{
	"nothing":    {},
	"a read":     {Type: unix.F_RDLCK, Start: 124, Len: 1},
	"a write":    {Type: unix.F_WRLCK, Start: 120, Len: 1},
	"checkpoint": {Type: unix.F_WRLCK, Start: 120, Len: 2},
	"recovery":   {Type: unix.F_WRLCK, Start: 120, Len: 3},
	"the start":  {Type: unix.F_WRLCK, Start: 120, Len: 8},
	"the end":    {Type: unix.F_WRLCK, Start: 0x40000000, Len: 512},
}

// held keeps the file open, and with it the lock.
var held *os.File

// hangHolding takes the lock that hep-test.json names and stops this process.
func hangHolding(home string) {
	var program historyProgram

	body, err := os.ReadFile(filepath.Join(home, historyProgramFile)) //nolint:gosec // G304: the test's own file.
	if err == nil {
		err = sonic.Unmarshal(body, &program)
	}

	lock, path := historyLocks[program.Hang], filepath.Join(home, ".local/share/hep/history/history.db")

	// Its last connection may still be closing: only the lock asked for is to be held.
	if err == nil {
		err = locking(path, historyLocks["the end"], func(file *os.File) error { return file.Close() })
	}

	if lock.Len > 0 && lock.Start < 1000 {
		// The -shm is there while someone has the database open.
		db, e := sqlite3.Open("file:" + path)
		if e == nil {
			e = errors.Join(db.BusyTimeout(10*time.Second), db.Exec("SELECT count(*) FROM setting"))
		}

		if err == nil {
			err = e
		}

		path += "-shm"
	}

	if err == nil && lock.Len > 0 {
		err = locking(path, lock, func(file *os.File) error {
			held = file

			return nil
		})
	}

	if err != nil {
		os.Exit(98)
	}

	unix.Kill(os.Getpid(), unix.SIGSTOP) //nolint:errcheck,gosec // The test sees that it did not stop.
}

// locking waits for a lock of the file path and calls then, which has it.
func locking(path string, lock unix.Flock_t, then func(*os.File) error) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: the test's own file.
	if err != nil {
		return err
	}

	if err = unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLKW, &lock); err != nil {
		return err
	}

	return then(file)
}
