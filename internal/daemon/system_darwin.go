package daemon

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func peer(socket int) (uid int, err error) {
	other, err := unix.GetsockoptXucred(socket, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return -1, err
	}

	return int(other.Uid), nil
}

// Memory is how many bytes of memory the process has, 0 when that is unknown.
func Memory(ctx context.Context, pid int) int64 {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()

	//nolint:gosec // G204: a number.
	out, err := exec.CommandContext(ctx, "/bin/ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}

	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0
	}

	return size << 10
}

// TrimProgram does nothing: macOS does not count a program's own pages.
func TrimProgram() {}
