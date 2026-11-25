package approvals_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/approvals"
)

// TestPublishKeepsADestinationCreatedMeanwhile: an empty directory another
// writer creates at the destination during the capture is neither replaced
// nor removed, and the staged bundle is discarded.
func TestPublishKeepsADestinationCreatedMeanwhile(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "bundle")

	writer, err := approvals.NewBundleWriter(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	if err = writer.Publish(); !errors.Is(err, approvals.ErrBundle) {
		t.Fatalf("publish over a new directory: %v; want a refusal", err)
	}

	if err = writer.Discard(); err != nil {
		t.Fatal(err)
	}

	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the other writer's directory: %v, %d entries; want it kept, empty", err, len(entries))
	}
}
