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
	if os.Getenv(helperEnv) == "1" { //nolint:forbidigo // the test binary's own re-exec switch.
		stuckProcess()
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
