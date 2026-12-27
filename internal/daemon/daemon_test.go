package daemon_test

import (
	"os"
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
