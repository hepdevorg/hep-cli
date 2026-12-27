package daemon

import (
	"errors"
	"net"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// Renew replaces this process's program with a new start of the one at path, and
// with it all of its memory. The process, its lock and its socket stay, and who
// connects meanwhile waits. It returns only when that failed. args get the
// descriptors Resume needs.
func (l *Lock) Renew(
	listener *net.UnixListener,
	path string,
	args func(lock, socket string) []string,
	env []string,
) error {
	socket, err := listener.File()
	if err != nil {
		return err
	}

	for _, file := range []*os.File{l.file, socket} {
		if _, err = unix.FcntlInt(file.Fd(), unix.F_SETFD, 0); err != nil {
			return err
		}
	}

	number := func(file *os.File) string { return strconv.Itoa(int(file.Fd())) }

	//nolint:gosec // G204: this program.
	return syscall.Exec(path, append([]string{path}, args(number(l.file), number(socket))...), env)
}

// Resume takes the lock and the socket over from the program before Renew.
func (p Place) Resume(lock, socket int) (*Lock, *net.UnixListener, error) {
	for _, fd := range []int{lock, socket} {
		var stat unix.Stat_t
		if err := unix.Fstat(fd, &stat); err != nil {
			return nil, nil, errNotStarted
		}

		unix.CloseOnExec(fd)
	}

	file := os.NewFile(uintptr(socket), "socket")

	listener, err := net.FileListener(file)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, nil, err
	}

	unixListener, ok := listener.(*net.UnixListener)
	if !ok {
		return nil, nil, errNotStarted
	}

	return &Lock{p, os.NewFile(uintptr(lock), p.PIDFile()), unixListener.Addr().String()}, unixListener, nil
}
