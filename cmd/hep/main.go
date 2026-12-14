// Command hep is the hepos command-line client.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// interruptGrace is how long a cancelled command may take to stop before
// the process exits anyway (for example while blocked writing to a stalled
// pipe, where it never sees the cancellation).
const interruptGrace = 2 * time.Second

// holdLimit bounds how long an interrupted hep waits for a Hold (storing a
// refresh token the issuer already rotated: twice the gateway's 10-second
// token-path bound) before it exits anyway.
var holdLimit = 20 * time.Second

func main() {
	ctx, stop := withSignals(context.Background(), os.Exit, interruptGrace)
	source := config.FromEnviron()
	env := &cli.Env{
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		Source:     source,
		Keyring:    credentials.OS(),
		Terminal:   isTerminal,
		ReadSecret: readSecret,
		Executable: os.Executable,
		Getwd:      os.Getwd,
		OpenURL:    openURL(source),
		EditBrain:  editBrain(source),
	}

	code := cli.Execute(ctx, env, os.Args[1:])

	stop()
	os.Exit(code)
}

// editBrain runs only the person's configured editor, never text from Brain.
// The editor gets the variables a child may read from source and those that
// find the person's desktop session (a graphical editor), no key.
func editBrain(source config.Source) func(ctx context.Context, editor, path string) error {
	return func(ctx context.Context, editor, path string) error { return runEditor(ctx, source, editor, path) }
}

// runEditor passes the temp path as a shell argument, not as part of the
// command text.
func runEditor(ctx context.Context, source config.Source, editor, path string) error {
	//nolint:gosec // The user explicitly configures the local editor; the private draft path is a separate argument.
	command := exec.CommandContext(
		ctx,
		"/bin/sh",
		"-c",
		"exec "+editor+` "$1"`,
		"hep-brain-editor",
		path,
	)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stderr, os.Stderr
	command.Env = source.Child(nil, config.BrowserNames...)

	return command.Run()
}

// readSecret prompts on stderr and reads one line from the terminal on stdin
// without echo.
func readSecret(prompt string) ([]byte, error) {
	fmt.Fprint(os.Stderr, prompt)

	secret, err := term.ReadPassword(int(os.Stdin.Fd()))

	fmt.Fprintln(os.Stderr)

	return secret, err
}

// withSignals returns a context cancelled by the first SIGINT or SIGTERM.
// If the command has not returned grace later, or on a second signal, it
// calls exitProcess with the interrupted exit code. While a section holds
// off the exit (exit.Hold: storing a refresh token the issuer already
// rotated), it waits past grace for it, up to holdLimit after the signal;
// a second signal still exits at once.
func withSignals(
	parent context.Context,
	exitProcess func(int),
	grace time.Duration,
) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 2)
	done := make(chan struct{})

	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	go func() {
		select {
		case <-signals:
		case <-done:
			return
		}

		cancel()

		limit := time.NewTimer(holdLimit)
		defer limit.Stop()

		timer := time.NewTimer(grace)
		defer timer.Stop()

		select {
		case <-signals:
		case <-timer.C:
			if finished := waitForHold(signals, done, limit.C); finished {
				return
			}
		case <-done:
			return
		}

		exitProcess(int(exit.Interrupted))
	}()

	stopped := false

	return ctx, func() {
		if stopped {
			return
		}

		stopped = true

		signal.Stop(signals)
		close(done)
		cancel()
	}
}

// waitForHold waits for the protected operation, then lets the command report
// its outcome. A second signal or the original deadline can end either wait.
func waitForHold(signals <-chan os.Signal, done <-chan struct{}, limit <-chan time.Time) (finished bool) {
	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()

	for exit.Held() {
		select {
		case <-signals:
			return false
		case <-limit:
			return false
		case <-done:
			return true
		case <-poll.C:
		}
	}

	report := time.NewTimer(200 * time.Millisecond)
	defer report.Stop()

	select {
	case <-done:
		return true
	case <-signals:
	case <-limit:
	case <-report.C:
	}

	return false
}

// isTerminal reports whether stream is an open file attached to a terminal.
func isTerminal(stream any) bool {
	file, ok := stream.(*os.File)

	return ok && term.IsTerminal(int(file.Fd()))
}

// openURL opens url in the default browser: open on macOS, xdg-open on
// Linux (the platforms hep is released for). The opener gets the variables
// a child may read from source and those that find the person's browser
// session, no key.
func openURL(source config.Source) func(ctx context.Context, url string) error {
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}

	return func(ctx context.Context, url string) error { return runOpener(ctx, source, opener, url) }
}

func runOpener(ctx context.Context, source config.Source, opener, url string) error {
	// G204: url is an https URL the Publish API returned.
	command := exec.CommandContext(ctx, opener, url) //nolint:gosec // see above.
	command.Env = source.Child(nil, config.BrowserNames...)

	return command.Run()
}
