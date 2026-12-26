package gateway_test

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// runnerLimit is far above what these programs take when hep ends them, and
// far below what they take when it does not.
const runnerLimit = 20 * time.Second

// writeProgram has a child process write the program: while the tests' own
// process had it open, a child another test starts would hold it too, and
// running it would fail with "text file busy".
func writeProgram(t *testing.T, home, name, script string) string {
	t.Helper()

	path := filepath.Join(home, name)

	//nolint:gosec // G204: a fixed command; the path is an argument.
	command := exec.CommandContext(t.Context(), "/bin/sh", "-c", `/bin/cat > "$1" && /bin/chmod 700 "$1"`, "sh", path)
	command.Stdin = strings.NewReader("#!/bin/sh\n" + script)

	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("write %s: %v, %s", path, err, out)
	}

	return path
}

func within(t *testing.T, what string, done <-chan error) {
	t.Helper()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("%s: %v", what, err)
		}
	case <-time.After(runnerLimit):
		t.Fatalf("%s: still waiting", what)
	}
}

// Catches a child of a tool that stalls and outlives the interrupted hep, which
// then waits for it and leaves its clone behind.
func TestRunnerEndsStalledChildren(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	// The child holds the output and this pipe as long as it lives.
	alive := filepath.Join(home, "alive")
	if err := syscall.Mkfifo(alive, 0o600); err != nil {
		t.Fatal(err)
	}

	git := writeProgram(t, home, "git", `exec 3>"$HOME/alive"
for clone; do :; done
echo partial >"$clone/partial"
/bin/sh -c 'trap "" TERM; echo "$1" >&3; sleep 60 & wait; sleep 60' child "$clone" &
wait
`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	source := config.Source{"HOME": home, "PATH": "/usr/bin:/bin", "TMPDIR": home}
	run := gateway.ExecRunner(source)
	installed, ended := make(chan error, 1), make(chan error, 1)
	cloned := make(chan string, 1)

	go func() {
		pipe, err := os.Open(alive) //nolint:gosec // G304: the test's own pipe.
		if err != nil {
			ended <- err

			return
		}

		reader := bufio.NewReader(pipe)

		line, err := reader.ReadString('\n')
		if err == nil {
			cloned <- strings.TrimSpace(line)

			_, err = io.Copy(io.Discard, reader)
		}

		ended <- err
	}()

	plugin := pluginFor(t, source, home, "prod", "kiro")

	go func() {
		if err := plugin.Install(ctx, func(c gateway.PluginCommand) error {
			_, err := run(ctx, git, c.Args[1:]...)

			return err
		}); err == nil {
			t.Error("the interrupted install succeeded")
		}

		installed <- nil
	}()

	var clone string
	select {
	case clone = <-cloned:
	case <-time.After(runnerLimit):
		t.Fatal("the program did not start")
	}

	if _, err := os.Stat(filepath.Join(clone, "partial")); err != nil {
		t.Fatal(err)
	}

	cancel()
	within(t, "install", installed)
	within(t, "the child", ended)

	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Errorf("the clone is still there: %v", err)
	}
}

// Catches a tool that succeeds and leaves a service running with its output
// open: a wait for the service, or a failure.
func TestRunnerLeavesServices(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	program := writeProgram(t, home, "tool", "sleep 30 &\necho done\n")
	done := make(chan error, 1)

	go func() {
		out, err := gateway.ExecRunner(config.Source{"HOME": home, "PATH": "/usr/bin:/bin"})(t.Context(), program)
		if string(out) != "done\n" {
			t.Errorf("output %q", out)
		}

		done <- err
	}()

	within(t, "the tool", done)
}

// Catches a tool that starts in the repository hep runs in, or that gets hep's
// keys.
func TestRunnerDirectoryAndKeys(t *testing.T) {
	t.Parallel()

	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	program := writeProgram(t, home, "tool", `/bin/pwd
echo "$PWD"
env | grep -c '^HEP_.*KEY'
echo "$HEP_BRAIN_API_URL"
`)

	out, err := gateway.ExecRunner(config.Source{
		"HOME":              home,
		"PATH":              "/usr/bin:/bin",
		"PWD":               "/",
		"HEP_BRAIN_API_KEY": "not-a-key",
		"HEP_FLOWS_API_KEY": "not-a-key",
		"HEP_BRAIN_API_URL": "https://brain.example",
	})(t.Context(), program)
	if want := home + "\n" + home + "\n0\nhttps://brain.example\n"; err != nil || string(out) != want {
		t.Errorf("%v\n%s\nwant\n%s", err, out, want)
	}
}

// Catches hep killing a tool that could clean up after itself, as git does with
// a half-made clone, and taking its clean exit for success.
func TestRunnerLetsProgramsCleanUp(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	started := filepath.Join(home, "started")
	if err := syscall.Mkfifo(started, 0o600); err != nil {
		t.Fatal(err)
	}

	program := writeProgram(t, home, "tool", `trap 'echo cleaned >"$HOME/cleaned"; exit 0' TERM
sleep 60 &
echo >"$HOME/started"
wait
`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		if _, err := os.ReadFile(started); err != nil { //nolint:gosec // G304: the test's own pipe.
			t.Error(err)
		}

		cancel()
	}()

	done := make(chan error, 1)

	go func() {
		if _, err := gateway.ExecRunner(
			config.Source{"HOME": home, "PATH": "/usr/bin:/bin"},
		)(
			ctx,
			program,
		); err == nil {
			t.Error("the stopped program succeeded")
		}

		done <- nil
	}()

	within(t, "the tool", done)

	if got := readHome(t, home, "cleaned"); got != "cleaned\n" {
		t.Errorf("cleaned %q", got)
	}
}
