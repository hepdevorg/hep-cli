package cli

import (
	"errors"
	"io"
	"math"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestChatTUICloseRestoresTerminalWithQueuedInputAndStalledOutput(t *testing.T) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no PTY for terminal fixture: %v", err)
	}

	t.Cleanup(func() { closeChatTerminalTestFile(t, master) })

	if err = unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}

	ptn, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}

	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(ptn), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { closeChatTerminalTestFile(t, slave) })

	fd := slave.Fd()
	if fd > math.MaxInt32 {
		t.Fatal("PTY file descriptor exceeds poll range")
		return
	}

	state, err := term.GetState(int(fd))
	if err != nil {
		t.Fatal(err)
	}

	flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}

	terminal, err := openChatTerminal("xterm-256color", slave, slave)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = io.WriteString(master, "queued draft text\n"); err != nil {
		t.Fatal(err)
	}

	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	if n, pollErr := unix.Poll(poll, 1000); pollErr != nil || n != 1 || poll[0].Revents&unix.POLLIN == 0 {
		t.Fatalf("fixture input was not queued: %d %v", n, pollErr)
	}

	fillChatTestPTYOutput(t, slave.Name())

	done := make(chan error, 1)

	go func() { done <- terminal.close() }()

	select {
	case closeErr := <-done:
		if closeErr != nil && closeErr.Error() != "could not close the Chat screen" {
			t.Fatal(closeErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("undrained terminal output blocked cleanup")
	}

	after, err := term.GetState(int(fd))
	if err != nil || !reflect.DeepEqual(state, after) {
		t.Fatalf("terminal mode was not restored: %v", err)
	}

	if got, flagsErr := unix.FcntlInt(fd, unix.F_GETFL, 0); flagsErr != nil || got != flags {
		t.Errorf("terminal file flags changed: got %d, want %d: %v", got, flags, flagsErr)
	}

	if n, pollErr := unix.Poll(poll, 0); pollErr != nil || n != 0 {
		t.Errorf("queued Chat input leaked into the restored terminal: %d %v", n, pollErr)
	}
}

func closeChatTerminalTestFile(t *testing.T, file *os.File) {
	t.Helper()

	if err := file.Close(); err != nil {
		t.Error(err)
	}
}

func fillChatTestPTYOutput(t *testing.T, device string) {
	t.Helper()

	fd, err := unix.Open(device, unix.O_WRONLY|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if closeErr := unix.Close(fd); closeErr != nil {
			t.Error(closeErr)
		}
	})

	var data [4096]byte

	// The master does not read: its bounded output queue eventually fills.
	for _, chunk := range [][]byte{data[:], data[:1]} {
		for {
			_, err = unix.Write(fd, chunk)
			if errors.Is(err, unix.EAGAIN) {
				break
			}

			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
