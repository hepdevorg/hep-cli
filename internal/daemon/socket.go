package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// socketLength is the longest path of a socket that Linux and macOS both take.
const socketLength = 103

// socket is where the daemon listens: beside the PID file, or, when that path is
// too long, in a short private directory. $XDG_RUNTIME_DIR is not used: it goes
// with the person's last session, and the daemon stays.
func (p Place) socket() (string, error) {
	path := filepath.Join(p.Dir, p.Name+".sock")
	if len(path) <= socketLength {
		return path, nil
	}

	sum := sha256.Sum256([]byte(p.Dir))
	dir := filepath.Join("/tmp", "hep-"+strconv.Itoa(os.Getuid())+"-"+hex.EncodeToString(sum[:6]))

	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}

	return filepath.Join(dir, p.Name+".sock"), private(dir)
}

// unlink removes a socket, and the short directory made for it.
func (p Place) unlink(socket string) error {
	err := ignoreMissing(os.Remove(socket))
	if dir := filepath.Dir(socket); err == nil && dir != p.Dir {
		err = ignoreMissing(os.Remove(dir))
	}

	return err
}

// Listen opens the socket for the holder of the lock, which takes the place of
// one a killed daemon left.
func (l *Lock) Listen(ctx context.Context) (*net.UnixListener, error) {
	path, err := l.place.socket()
	if err != nil {
		return nil, err
	}

	l.socket = path

	if err = ignoreMissing(os.Remove(path)); err != nil {
		return nil, err
	}

	var config net.ListenConfig

	listener, err := config.Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}

	unixListener, ok := listener.(*net.UnixListener)
	if !ok {
		return nil, errors.Join(errors.New("not a unix socket"), listener.Close())
	}

	// Release does, unless the path is a successor's by then.
	unixListener.SetUnlinkOnClose(false)

	if err = os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, listener.Close())
	}

	return unixListener, nil
}

// errStranger is the other end of a socket being another person's process.
var errStranger = exit.New(exit.Blocked, "the other end of the socket is not a process of yours")

// Accept is the next connection from a process of the same person. Others are
// dropped.
func Accept(listener *net.UnixListener) (*net.UnixConn, error) {
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			return nil, err
		}

		if samePerson(conn) == nil {
			return conn, nil
		}

		conn.Close() //nolint:errcheck,gosec // Nothing was said.
	}
}

// Dial connects to the daemon.
func (r *Running) Dial(ctx context.Context, wait time.Duration) (*net.UnixConn, error) {
	dialer := net.Dialer{Timeout: wait}

	conn, err := dialer.DialContext(ctx, "unix", r.Socket)
	if err != nil {
		return nil, err
	}

	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, errors.Join(errStranger, conn.Close())
	}

	if err = samePerson(unixConn); err != nil {
		return nil, errors.Join(err, conn.Close())
	}

	return unixConn, nil
}

func samePerson(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}

	uid, asked := -1, error(nil)

	if err = raw.Control(func(fd uintptr) { uid, asked = peer(int(fd)) }); err != nil {
		return err
	}

	if asked != nil {
		return asked
	}

	if uid != unix.Getuid() {
		return errStranger
	}

	return nil
}
