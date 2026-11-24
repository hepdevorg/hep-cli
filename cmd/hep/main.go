// Command hep is the hepos command-line client.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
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

func main() {
	ctx, stop := withSignals(context.Background(), os.Exit, interruptGrace)
	env := &cli.Env{
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		Source:     config.FromEnviron(),
		Keyring:    credentials.OS(),
		Terminal:   isTerminal,
		ReadSecret: readSecret,
		Executable: os.Executable,
		Getwd:      os.Getwd,
	}

	code := cli.Execute(ctx, env, os.Args[1:])

	stop()
	os.Exit(code)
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
// calls exitProcess with the interrupted exit code.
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

		timer := time.NewTimer(grace)
		defer timer.Stop()

		select {
		case <-signals:
		case <-timer.C:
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

// isTerminal reports whether stream is an open file attached to a terminal.
func isTerminal(stream any) bool {
	file, ok := stream.(*os.File)

	return ok && term.IsTerminal(int(file.Fd()))
}
