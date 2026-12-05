package cli

import "golang.org/x/sys/unix"

func flushChatTerminalInput(fd int) error {
	const fRead = 1 // TIOCFLUSH takes the FREAD/FWRITE bitmask, not a tcflush selector.

	return unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, fRead)
}
