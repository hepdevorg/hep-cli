package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	case "renewal":
		renewingProcess()
	}

	os.Exit(m.Run())
}

// opener writes an executable shell script standing in for xdg-open or open.
func opener(t *testing.T, script string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "opener")
	//nolint:gosec // The test's own script must be executable.
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}

	return path
}

// TestOpenerOutlivesHep: an opener that became the browser counts as opened
// after a short wait, runs in a process group of its own (so Ctrl+C in hep's
// terminal misses it) and survives hep being cancelled.
func TestOpenerOutlivesHep(t *testing.T) {
	dir := t.TempDir()
	address := filepath.Join(dir, "page")

	for _, name := range []string{address, address + ".out"} {
		if err := syscall.Mkfifo(name, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// It stays open until the page is written, then reports its own IDs.
	browser := opener(t, `cat "$1" >/dev/null; echo $$ $(ps -o pgid= -p $$) >"$1.out"`+"\n")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	if err := startOpener(ctx, []string{browser}, address, 50*time.Millisecond); err != nil {
		t.Fatalf("a running browser was reported as not opened: %v", err)
	}

	cancel()

	report := make(chan string, 1)

	go func() {
		if err := os.WriteFile(address, []byte("close"), 0o600); err != nil {
			report <- err.Error()

			return
		}

		body, err := os.ReadFile(address + ".out") //nolint:gosec // The test's own pipe.
		if err != nil {
			report <- err.Error()

			return
		}

		report <- string(body)
	}()

	select {
	case ids := <-report:
		if fields := strings.Fields(ids); len(fields) != 2 || fields[0] != fields[1] {
			t.Fatalf("the browser shares hep's process group: %q", ids)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelling hep closed the browser")
	}
}

// TestCancelledEditorKeepsTheText: an editor cut off by a cancelled hep gets
// the signal of a closed terminal, on which editors save a recovery copy.
func TestCancelledEditorKeepsTheText(t *testing.T) {
	dir := t.TempDir()
	draft := filepath.Join(dir, "draft.md")

	if err := syscall.Mkfifo(draft+".open", 0o600); err != nil {
		t.Fatal(err)
	}

	editor := opener(t, `trap 'echo recovered >"$1.save"; kill $!; exit 1' HUP
sleep 30 & echo open >"$1.open"; wait
`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	result := make(chan error, 1)

	go func() { result <- editBrain(ctx, editor, draft) }()

	// Opening the pipe waits for the editor to write to it.
	if _, err := os.ReadFile(draft + ".open"); err != nil { //nolint:gosec // The test's own pipe.
		t.Fatal(err)
	}

	cancel()

	if err := <-result; err == nil {
		t.Error("a cut-off editor was reported as finished")
	}

	body, err := os.ReadFile(draft + ".save") //nolint:gosec // The test's own file.
	if err != nil || string(body) != "recovered\n" {
		t.Errorf("the editor's recovery copy = %q, %v", body, err)
	}
}

func TestOpenerFailureIsReported(t *testing.T) {
	if startOpener(t.Context(), []string{opener(t, "exit 3\n")}, "https://example.com", 10*time.Second) == nil {
		t.Fatal("an opener that failed was reported as opened")
	}

	if startOpener(
		t.Context(),
		[]string{filepath.Join(t.TempDir(), "missing")},
		"https://example.com",
		time.Second,
	) == nil {
		t.Fatal("a missing opener was reported as opened")
	}
}

// TestOpenerOnWSL: without xdg-open the page opens in the browser of Windows,
// whole and once, and only there are the programs of Windows tried.
func TestOpenerOnWSL(t *testing.T) {
	const address = "https://example.com/authorize?client=a&state=b c"

	bin := t.TempDir()
	log := filepath.Join(bin, "log")

	for name, script := range map[string]string{
		"wslview":      "echo refused >>" + log + "\nexit 1\n",
		"rundll32.exe": `echo "$#:$1 $2" >>` + log + "\n",
	} {
		if err := os.Rename(opener(t, script), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("PATH", bin)

	if err := openWith(t.Context(), openers("linux", true), address, 10*time.Second); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(log) //nolint:gosec // The test's own file.
	if err != nil {
		t.Fatal(err)
	}

	if want := "refused\n2:url.dll,FileProtocolHandler " + address + "\n"; string(got) != want {
		t.Errorf("opened with %q, want %q", got, want)
	}

	if openWith(t.Context(), openers("linux", false), address, 10*time.Second) == nil {
		t.Error("a program of Windows was tried outside WSL")
	}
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
