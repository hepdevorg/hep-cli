package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// helperEnv makes the test binary act as a hep process that is stuck (as
// when blocked writing to a stalled pipe) and never looks at its context.
const helperEnv = "HEP_TEST_STUCK_PROCESS"

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) { //nolint:forbidigo // the test binary's own re-exec switch.
	case "1":
		stuckProcess()
	case "held":
		heldProcess()
	case "release-and-report":
		releaseAndReport()
	}

	os.Exit(m.Run())
}

// stuckProcess installs hep's signal handling, says so, and never returns.
func stuckProcess() {
	withSignals(context.Background(), os.Exit, 200*time.Millisecond)

	if _, err := os.Stdout.WriteString("ready\n"); err != nil { //nolint:forbidigo // the helper's own stdout.
		os.Exit(1)
	}

	select {}
}

// heldProcess is stuckProcess inside a Hold that never ends (a refresh
// whose store hangs), with a 1.5 s bound on waiting for it.
func heldProcess() {
	holdLimit = 1500 * time.Millisecond

	exit.Hold()
	stuckProcess()
}

func releaseAndReport() {
	holdLimit = 1500 * time.Millisecond
	ctx, stop := withSignals(context.Background(), os.Exit, 200*time.Millisecond)
	release := exit.Hold()

	if _, err := os.Stdout.WriteString("ready\n"); err != nil { //nolint:forbidigo // the helper's own stdout.
		os.Exit(1)
	}

	<-ctx.Done()
	<-time.After(350 * time.Millisecond)
	release()
	// Model formatting and delivering an interrupted credential outcome.
	<-time.After(80 * time.Millisecond)
	stop()
	os.Exit(0)
}

// startHelper starts the test binary as a helper of kind and waits until it
// is ready; done closes when it exits, with its exit error in *result.
func startHelper(t *testing.T, kind string) (command *exec.Cmd, done chan struct{}, result *error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	command = exec.CommandContext(ctx, self, "-test.run=^$") //nolint:gosec // G204: the test binary itself.

	//nolint:forbidigo // the child inherits the test environment.
	command.Env = append(os.Environ(), helperEnv+"="+kind)

	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err = command.Start(); err != nil {
		t.Fatal(err)
	}

	ready := make([]byte, len("ready\n"))
	if _, err = stdout.Read(ready); err != nil {
		t.Fatal(err)
	}

	done, result = make(chan struct{}), new(error)

	go func() {
		*result = command.Wait()

		close(done)
	}()

	return command, done, result
}

func interrupted(err error) bool {
	exitErr, ok := errors.AsType[*exec.ExitError](err)

	return ok && exitErr.ExitCode() == int(exit.Interrupted)
}

// An interrupt waits for a Hold (storing a rotated refresh token) past the
// usual grace, up to its bound, then exits 130.
func TestInterruptWaitsForHold(t *testing.T) {
	t.Parallel()

	command, done, result := startHelper(t, "held")
	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
		t.Fatalf("exited inside the hold: %v", *result)
	case <-time.After(800 * time.Millisecond):
	}

	<-done

	if !interrupted(*result) {
		t.Fatalf("held process after SIGINT: %v; want exit %d", *result, exit.Interrupted)
	}
}

func TestInterruptAllowsReportingAfterHold(t *testing.T) {
	t.Parallel()

	command, done, result := startHelper(t, "release-and-report")
	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	<-done

	if *result != nil {
		t.Fatalf("process exited before reporting the interrupted outcome: %v", *result)
	}
}

// A second interrupt exits at once, hold or not.
func TestSecondInterruptSkipsHold(t *testing.T) {
	t.Parallel()

	command, done, result := startHelper(t, "held")
	for range 2 {
		if err := command.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}

		<-time.After(50 * time.Millisecond)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a second interrupt did not exit at once")
	}

	if !interrupted(*result) {
		t.Fatalf("after two SIGINTs: %v", *result)
	}
}

// A command that never returns still exits 130 shortly after SIGINT.
func TestInterruptExitsWhenStuck(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	command := exec.CommandContext(ctx, self, "-test.run=^$") //nolint:gosec // G204: the test binary itself.

	//nolint:forbidigo // the child inherits the test environment.
	command.Env = append(os.Environ(), helperEnv+"=1")

	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err = command.Start(); err != nil {
		t.Fatal(err)
	}

	ready := make([]byte, len("ready\n"))
	if _, err = stdout.Read(ready); err != nil {
		t.Fatal(err)
	}

	if err = command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}

	err = command.Wait()

	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exitErr.ExitCode() != int(exit.Interrupted) {
		t.Fatalf("stuck process after SIGINT: %v; want exit %d", err, exit.Interrupted)
	}
}
