// Command hep is the hepos command-line client.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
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
	source := config.FromEnviron()

	os.Exit(run(&cli.Env{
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
		EditBrain:  editBrain,
		Exec:       execProgram,
	}, os.Args[1:]))
}

// run runs the command line args under the process's signal handling and
// returns the exit code.
func run(env *cli.Env, args []string) int {
	ctx, stop := withSignals(context.Background(), os.Exit, interruptGrace)
	defer stop()

	return cli.Execute(ctx, env, args)
}

// execProgram replaces hep with the program at path, in hep's environment.
func execProgram(path string, argv []string) error {
	return syscall.Exec(path, argv, os.Environ()) //nolint:gosec // G204: a harness binary found on PATH.
}

// editBrain runs only the person's configured editor, never text from Brain.
// Pass the temp path as a shell argument, not as part of the command text.
// When hep is cancelled, the editor gets SIGHUP and a moment to keep the text:
// editors save a recovery copy on it, as they do when their terminal closes.
func editBrain(ctx context.Context, editor, path string) error {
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
	command.Env = []string{}
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGHUP) }
	command.WaitDelay = interruptGrace / 2

	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "HEP_BRAIN_API_KEY=") {
			command.Env = append(command.Env, item)
		}
	}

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

// withSignals returns a context cancelled by the first SIGINT, SIGTERM or
// SIGHUP. If the command has not returned grace later, or on a second SIGINT
// or SIGTERM, it calls exitProcess with the interrupted exit code. While a
// section holds off the exit (exit.Hold: storing a refresh token the issuer
// already rotated), it waits past grace for it, up to holdLimit after the
// signal; a second SIGINT or SIGTERM still exits at once.
//
// SIGHUP never counts as a second signal: nobody asks twice with it. A closing
// terminal sends it more than once, and a program that ends its children can
// send it together with SIGTERM. Under nohup it stays ignored.
func withSignals(
	parent context.Context,
	exitProcess func(int),
	grace time.Duration,
) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	signals := make(chan os.Signal, 2)
	done := make(chan struct{})

	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	// Once cancelled, nothing reads hangups, so later ones are dropped.
	hangups := make(chan os.Signal, 1)
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Notify(hangups, syscall.SIGHUP)
	}

	go func() {
		again := (<-chan os.Signal)(signals)

		select {
		case <-signals:
		case <-hangups:
			again = afterFirst(signals, done)
		case <-done:
			return
		}

		cancel()

		limit := time.NewTimer(holdLimit)
		defer limit.Stop()

		timer := time.NewTimer(grace)
		defer timer.Stop()

		select {
		case <-again:
		case <-timer.C:
			if finished := waitForHold(again, done, limit.C); finished {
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
		signal.Stop(hangups)
		close(done)
		cancel()
	}
}

// afterFirst is signals without the first one, until done.
func afterFirst(signals <-chan os.Signal, done <-chan struct{}) <-chan os.Signal {
	rest := make(chan os.Signal, 1)

	go func() {
		select {
		case <-signals:
		case <-done:
			return
		}

		select {
		case second := <-signals:
			rest <- second
		case <-done:
		}
	}()

	return rest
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

// openURL opens url in the default browser, with the first opener that works.
func openURL(source config.Source) func(ctx context.Context, url string) error {
	wsl := source["WSL_DISTRO_NAME"] != "" || source["WSL_INTEROP"] != ""

	return func(ctx context.Context, url string) error {
		return openWith(ctx, openers(runtime.GOOS, wsl), url, openerSettle)
	}
}

// openers are the commands that open a page on goos, in the order to try
// them (the platforms hep is released for). WSL rarely has xdg-open, and its
// browser is the one of Windows. explorer.exe opens a folder for a long
// address, and cmd.exe splits one at "&": rundll32.exe does neither.
func openers(goos string, wsl bool) [][]string {
	if goos == "darwin" {
		return [][]string{{"open"}}
	}

	if !wsl {
		return [][]string{{"xdg-open"}, {"gio", "open"}}
	}

	const handler = "url.dll,FileProtocolHandler"

	return [][]string{
		{"xdg-open"},
		{"wslview"},
		{"rundll32.exe", handler},
		// Where Windows programs are not on PATH.
		{"/mnt/c/Windows/System32/rundll32.exe", handler},
	}
}

func openWith(ctx context.Context, openers [][]string, url string, settle time.Duration) error {
	var errs []error

	for _, opener := range openers {
		err := startOpener(ctx, opener, url, settle)
		if err == nil {
			return nil
		}

		errs = append(errs, err)

		if ctx.Err() != nil {
			break
		}
	}

	return errors.Join(errs...)
}

// openerSettle is how long an opener may take to fail. One still running
// after it became the browser itself, as xdg-open can.
const openerSettle = 2 * time.Second

// startOpener runs opener on url in a session of its own, so neither a
// cancelled hep nor Ctrl+C in its terminal closes the browser it started.
func startOpener(ctx context.Context, opener []string, url string, settle time.Duration) error {
	//nolint:gosec // The destination is a validated URL or a private file.
	command := exec.CommandContext(
		context.WithoutCancel(ctx),
		opener[0],
		append(opener[1:len(opener):len(opener)], url)...)
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := command.Start(); err != nil {
		return err
	}

	done := make(chan error, 1)

	go func() { done <- command.Wait() }()

	timer := time.NewTimer(settle)
	defer timer.Stop()

	select {
	case err := <-done:
		return err
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
