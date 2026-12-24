package cli_test

import (
	"bytes"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// screen is the person's side of the pseudo-terminal a command runs in:
// what the command drew there and the keys typed into it.
type screen struct {
	t      *testing.T
	master *os.File
	chunks chan []byte
	// seen is everything drawn so far; mark is how much of it, squashed,
	// earlier expectations consumed.
	seen string
	mark int
}

// openTTY makes the next commands run in a 100x24 pseudo-terminal.
func (f *fixture) openTTY() *screen {
	f.t.Helper()

	master, tty, err := pty.Open()
	if err != nil {
		f.t.Fatal(err)
	}

	if err := pty.Setsize(master, &pty.Winsize{Rows: 24, Cols: 100}); err != nil {
		f.t.Fatal(err)
	}

	s := &screen{t: f.t, master: master, chunks: make(chan []byte)}
	closed := make(chan struct{})

	go func() {
		defer close(s.chunks)

		for {
			chunk := make([]byte, 4096)

			n, err := master.Read(chunk)
			if n > 0 {
				select {
				case s.chunks <- chunk[:n]:
				case <-closed:
					return
				}
			}

			if err != nil {
				return
			}
		}
	}()

	f.t.Cleanup(func() {
		close(closed)
		tty.Close()    //nolint:errcheck,gosec // Test teardown.
		master.Close() //nolint:errcheck,gosec // Test teardown.
	})

	if f.env == nil {
		f.env = config.Source{}
	}

	f.env["TERM"] = "xterm-256color"
	f.tty, f.terminal = tty, true

	return s
}

// start runs args in the terminal; the exit code arrives on the channel.
func (s *screen) start(f *fixture, args ...string) <-chan int {
	done := make(chan int, 1)

	go func() {
		_, _, code := f.run("", args...)
		done <- code
	}()

	return done
}

// ptyWait is how long a terminal test waits for the command to draw or end
// before it calls the command hung. A command draws within about a second,
// even with the machine's CPUs saturated; each prompt adds half a second
// while it waits for the terminal to answer a query the test's terminal
// never answers. The test machines also stall every process for seconds
// under memory or disk pressure (Linux PSI "full" stalls), and 10 seconds
// failed a few times there with nothing drawn at all. 30 seconds still
// fails a hung command long before go test's own timeout.
const ptyWait = 30 * time.Second

// hung fails the test with what the terminal showed and the stacks of the
// commands still running in a terminal, which say where one hangs.
func (s *screen) hung(format string, args ...any) {
	s.t.Helper()

	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]

	var commands []string

	for _, stack := range bytes.Split(stacks, []byte("\n\n")) {
		if bytes.Contains(stack, []byte("(*screen).start")) {
			commands = append(commands, string(stack))
		}
	}

	s.t.Fatalf(format+"\n%s\ncommands still running:\n%s", append(args, ansi.Strip(s.seen),
		strings.Join(commands, "\n\n"))...)
}

// squash is drawn text without escape sequences or white space, which a
// renderer may replace with cursor moves.
func squash(text string) string { return strings.Join(strings.Fields(ansi.Strip(text)), "") }

// expect waits until the terminal shows text after what earlier
// expectations matched.
func (s *screen) expect(text string) {
	s.t.Helper()

	want := squash(text)
	timeout := time.After(ptyWait)

	for {
		if at := strings.Index(squash(s.seen)[s.mark:], want); at >= 0 {
			s.mark += at + len(want)

			return
		}

		select {
		case chunk, ok := <-s.chunks:
			if !ok {
				s.t.Fatalf("the terminal closed before showing %q:\n%s", text, ansi.Strip(s.seen))
			}

			s.seen += string(chunk)
		case <-timeout:
			s.hung("the terminal never showed %q:", text)
		}
	}
}

func (s *screen) keys(keys string) {
	s.t.Helper()

	if _, err := s.master.Write([]byte(keys)); err != nil {
		s.t.Fatal(err)
	}
}

// exit waits for the command and returns its exit code, draining the
// terminal meanwhile.
func (s *screen) exit(done <-chan int) int {
	s.t.Helper()

	timeout := time.After(ptyWait)

	for {
		select {
		case code := <-done:
			return code
		case chunk, ok := <-s.chunks:
			if ok {
				s.seen += string(chunk)
			}
		case <-timeout:
			s.hung("the command never ended:")
		}
	}
}

const (
	keyDown  = "\x1b[B"
	keyRight = "\x1b[C"
	keyEnter = "\r"
)

// TestGatewayConfirmKeys: the yes/no prompt answers no on Enter, and an
// arrow moves the answer to yes.
func TestGatewayConfirmKeys(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()
	term := f.openTTY()

	done := term.start(f, "install", "--harness", "omp")
	term.expect("Continue?")
	term.expect("y/n answer · ←/→ choose · enter confirm")
	term.keys(keyEnter)
	term.expect("✗ Continue? No")

	if code := term.exit(done); code != 0 {
		t.Fatalf("Enter = %d:\n%s", code, ansi.Strip(term.seen))
	}

	term.expect("hep: cancelled; nothing was changed")
	assertSame(t, before, f.snapshot(), "a declined install")

	done = term.start(f, "install", "--harness", "omp")
	term.expect("y/n answer · ←/→ choose · enter confirm")
	term.keys(keyRight + keyEnter)
	term.expect("✓ Continue? Yes")

	if code := term.exit(done); code != 0 || !f.exists(".omp/agent/"+ompExtension) {
		t.Fatalf("→ Enter = %d:\n%s", code, ansi.Strip(term.seen))
	}
}
