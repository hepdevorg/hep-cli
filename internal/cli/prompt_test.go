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
	"github.com/hepdevorg/hep-cli/internal/exit"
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

// TestGatewayPicksOMPProfilesWithKeys: in a terminal the profile picker is
// driven with keys, keeps the profiles that have the Gateway up to date and
// leaves a summary of the pick.
func TestGatewayPicksOMPProfilesWithKeys(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "omp")

	term := f.openTTY()
	done := term.start(f, "install", "gateway", "--harness", "omp")

	// The offer is home and work (default has it): tick work alone.
	term.expect("Install into these omp profiles:")
	term.expect("home")
	term.expect("work")
	term.expect("Already installed, updated too: default")
	term.keys(keyDown + " " + keyEnter)
	term.expect("✓ Install into these omp profiles work")
	term.expect("Write these changes?")
	term.keys("y")
	term.expect("✓ Write these changes? Yes")

	if code := term.exit(done); code != 0 {
		t.Fatalf("install = %d:\n%s", code, ansi.Strip(term.seen))
	}

	if f.exists(".omp/profiles/home/agent/"+ompExtension) || !f.exists(".omp/profiles/work/agent/"+ompExtension) ||
		!f.exists(".omp/agent/"+ompExtension) {
		t.Fatal("the picked profile was not installed alone")
	}
}

// TestGatewayPickerKeys: the harness picker refuses OpenCode without
// --opencode-key-file, needs a harness to continue, and q or Ctrl+C leave
// everything as it was.
func TestGatewayPickerKeys(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	before := f.snapshot()
	term := f.openTTY()

	// OpenCode is the fourth harness; a unticks every other one.
	done := term.start(f, "install", "gateway", "--auth", "key")
	term.expect("Connect these harnesses to")
	term.keys("4")
	term.expect("--opencode-key-file")
	term.keys("a" + keyEnter)
	term.expect("Tick at least one harness, or q to cancel.")
	term.keys("q")

	if code := term.exit(done); code != int(exit.Usage) {
		t.Fatalf("q = %d:\n%s", code, ansi.Strip(term.seen))
	}

	// Past the first run's last frame, the help line is the live picker's.
	term.expect("hep: cancelled; nothing was changed")

	done = term.start(f, "install", "gateway", "--auth", "key")
	term.expect("enter confirm · q cancel")
	term.keys("\x03")

	if code := term.exit(done); code != int(exit.Interrupted) {
		t.Fatalf("Ctrl+C = %d:\n%s", code, ansi.Strip(term.seen))
	}

	assertSame(t, before, f.snapshot(), "a cancelled pick")
}

// TestGatewayPickerOMPProfilesInNote: the omp row counts the profiles that
// have the Gateway and lists each one's state in its note, one per line in
// the terminal UI and joined in the numbered prompt.
func TestGatewayPickerOMPProfilesInNote(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.withOMPProfiles()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "omp", "--omp-profile", "all")

	term := f.openTTY()
	done := term.start(f, "install", "gateway")
	term.expect("omp 19.1.1  installed in 3 profiles")
	term.expect("profile default installed")
	term.expect("profile home installed")
	term.expect("profile work installed")
	term.keys("q")

	if code := term.exit(done); code != int(exit.Usage) {
		t.Fatalf("q = %d:\n%s", code, ansi.Strip(term.seen))
	}

	f.tty = nil

	_, stderr, _ := f.run("q\n", "install", "gateway")
	if !strings.Contains(stderr, "[x] omp 19.1.1 (installed in 3 profiles): profile default installed; "+
		"profile home installed; profile work installed; ") {
		t.Fatalf("the numbered prompt's omp row:\n%s", stderr)
	}
}

// TestInstallCtrlCStopsEveryProduct: Ctrl+C, which the terminal UI reads as
// a key, interrupts hep install as SIGINT would: exit 130, nothing written,
// and the products after the current one are never asked.
func TestInstallCtrlCStopsEveryProduct(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()
	term := f.openTTY()

	done := term.start(f, "install", "--harness", "omp")
	term.expect("Set up these hepos products:")
	term.keys(keyEnter)
	term.expect("Write these changes?")
	term.expect("y/n answer · ←/→ choose · enter confirm")
	term.keys("\x03")

	if code := term.exit(done); code != int(exit.Interrupted) {
		t.Fatalf("Ctrl+C = %d:\n%s", code, ansi.Strip(term.seen))
	}

	if strings.Contains(squash(term.seen), squash("== hepos MCP Gateway")) {
		t.Fatalf("hep install went on to the next product:\n%s", ansi.Strip(term.seen))
	}

	assertSame(t, before, f.snapshot(), "an interrupted install")
}

// TestGatewayConfirmKeys: the yes/no prompt answers no on Enter, and an
// arrow moves the answer to yes.
func TestGatewayConfirmKeys(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()
	term := f.openTTY()

	done := term.start(f, "install", "gateway", "--harness", "omp")
	term.expect("Write these changes?")
	term.expect("y/n answer · ←/→ choose · enter confirm")
	term.keys(keyEnter)
	term.expect("✗ Write these changes? No")

	if code := term.exit(done); code != 0 {
		t.Fatalf("Enter = %d:\n%s", code, ansi.Strip(term.seen))
	}

	term.expect("hep: cancelled; nothing was changed")
	assertSame(t, before, f.snapshot(), "a declined install")

	done = term.start(f, "install", "gateway", "--harness", "omp")
	term.expect("y/n answer · ←/→ choose · enter confirm")
	term.keys(keyRight + keyEnter)
	term.expect("✓ Write these changes? Yes")

	if code := term.exit(done); code != 0 || !f.exists(".omp/agent/"+ompExtension) {
		t.Fatalf("→ Enter = %d:\n%s", code, ansi.Strip(term.seen))
	}
}
