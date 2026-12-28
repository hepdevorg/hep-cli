package daemon

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func peer(socket int) (uid int, err error) {
	other, err := unix.GetsockoptUcred(socket, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return -1, err
	}

	return int(other.Uid), nil
}

// Memory is how many bytes of memory the process has, 0 when that is unknown.
func Memory(_ context.Context, pid int) int64 {
	body, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/statm")
	if err != nil {
		return 0
	}

	fields := strings.Fields(string(body))
	if len(fields) < 2 {
		return 0
	}

	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}

	return pages * int64(os.Getpagesize())
}

// TrimProgram gives back the pages of the program itself. They are unchanged
// copies of its file: those it still needs come back from there.
func TrimProgram() {
	program, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return
	}

	maps, err := os.ReadFile("/proc/self/smaps")
	if err != nil {
		return
	}

	var from, to uint64

	for line := range bytes.Lines(maps) {
		fields := strings.Fields(string(line))

		switch {
		case len(fields) >= 5 && !strings.HasSuffix(fields[0], ":"):
			from, to = 0, 0

			if len(fields) == 6 && fields[5] == program && !strings.Contains(fields[1], "w") {
				low, high, _ := strings.Cut(fields[0], "-")
				from, _ = strconv.ParseUint(low, 16, 64) //nolint:errcheck // The kernel's own numbers.
				to, _ = strconv.ParseUint(high, 16, 64)  //nolint:errcheck // As above.
			}
		case len(fields) >= 2 && fields[0] == "Anonymous:" && fields[1] == "0" && to > from:
			// None of its pages was written to, so none is lost.
			//nolint:errcheck // Advice: without it the pages only stay.
			unix.Syscall(unix.SYS_MADVISE, uintptr(from), uintptr(to-from), unix.MADV_DONTNEED)
		}
	}
}
