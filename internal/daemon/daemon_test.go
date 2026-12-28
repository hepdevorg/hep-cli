package daemon_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/daemon"
)

// Regression: shutdown while a command starts the process says that none runs,
// and it runs a moment later.
func TestSettleWaitsForAStart(t *testing.T) {
	place := daemon.Place{Dir: filepath.Join(t.TempDir(), "state"), Name: "test"}

	if err := place.Settle(t.Context(), time.Minute); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(place.Dir); !os.IsNotExist(err) {
		t.Fatalf("it made the directory: %v", err)
	}

	leave, err := place.Gate(t.Context(), time.Second) // as a command that starts one
	if err != nil {
		t.Fatal(err)
	}

	settled := make(chan error, 1)

	go func() { settled <- place.Settle(t.Context(), time.Minute) }()

	select {
	case err = <-settled:
		t.Fatalf("it did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	leave()

	if err = <-settled; err != nil {
		t.Fatal(err)
	}
}

// Regression: a process whose PID file someone deleted goes on beside its
// successor.
func TestLockIsMine(t *testing.T) {
	place := daemon.Place{Dir: filepath.Join(t.TempDir(), "state"), Name: "test"}

	lock, err := place.Take()
	if err != nil {
		t.Fatal(err)
	}

	defer lock.Release() //nolint:errcheck // The directory goes with the test.

	if !lock.Mine() {
		t.Fatal("a lock just taken is not the process's own")
	}

	if err = os.Rename(place.PIDFile(), place.PIDFile()+".old"); err != nil {
		t.Fatal(err)
	}

	if lock.Mine() {
		t.Error("without its file it still is")
	}

	if err = os.WriteFile(place.PIDFile(), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if lock.Mine() {
		t.Error("with another one's file it still is")
	}
}

// Regression: a caller that gives up, by Ctrl-C or because its time is over, kills a
// process that is just slow.
func TestStopThatIsGivenUpKillsNobody(t *testing.T) {
	place := daemon.Place{Dir: filepath.Join(t.TempDir(), "state"), Name: "test"}

	holder := exec.CommandContext(t.Context(), os.Args[0]) //nolint:gosec // G204: this test binary.
	holder.Env = append(holder.Environ(), holding+"="+place.Dir)

	ready, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err = holder.Start(); err != nil {
		t.Fatal(err)
	}

	defer holder.Wait()         //nolint:errcheck // It is killed below.
	defer holder.Process.Kill() //nolint:errcheck // As above.

	if _, err = ready.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())

	_, err = place.Stop(ctx, func(context.Context, *daemon.Running) error {
		cancel()

		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("it ended with %v", err)
	}

	<-time.After(200 * time.Millisecond) // for a signal to do its work

	if now, err := place.Find(); err != nil || now == nil || now.PID != holder.Process.Pid {
		t.Errorf("the process that holds the lock is %+v, %v", now, err)
	}
}

// holding has this test binary hold the lock of a place until it is killed.
const holding = "HEP_TEST_HOLDING"

func TestMain(m *testing.M) {
	dir := os.Getenv(holding) //nolint:forbidigo // the test's own switch.
	if dir == "" {
		os.Exit(m.Run())
	}

	lock, err := daemon.Place{Dir: dir, Name: "test"}.Take()
	if err == nil {
		err = lock.Announce(filepath.Join(dir, "test.sock"), time.Now())
	}

	if err != nil {
		os.Exit(1)
	}

	os.Stdout.WriteString("+") //nolint:errcheck,forbidigo,gosec // The parent waits for it.

	// Not an empty select: without cgo the runtime takes that for a deadlock.
	<-time.After(time.Hour)
}
