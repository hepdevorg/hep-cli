package approvals_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/approvals"
)

const bundleManifest = `{"schema":"hepa.manifest/v1","workspace_id":"0b7c3f2e-9d41-4c55-8a1e-2f6d7c8e9a10",` +
	`"proposal_id":"p","type":"visual","title":"T","source":{"repository":"github.com/a/b",` +
	`"commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","covered":[]},"captures":[],"capture_env":{"tool":"hep"}}`

// A manifest another writer changed after hep read it is not overwritten,
// and no temporary file is left behind.
func TestSetPolicyRefusesAManifestChangedMeanwhile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")

	if err := os.WriteFile(path, []byte(bundleManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	b, err := approvals.OpenBundle(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})

	other := strings.Replace(bundleManifest, `"title":"T"`, `"title":"U"`, 1)
	if err = os.WriteFile(path, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}

	if err = b.SetPolicy("5f0e8d2c-1b3a-4c7d-9e6f-a1b2c3d4e5f6"); !errors.Is(err, approvals.ErrBundle) {
		t.Fatalf("SetPolicy over a changed manifest = %v; want ErrBundle", err)
	}

	got, err := os.ReadFile(path) //nolint:gosec // G304: the test's own bundle.
	if err != nil || string(got) != other {
		t.Fatalf("manifest.json = %q, %v; want the other writer's", got, err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("bundle holds %v, %v; want manifest.json only", entries, err)
	}
}
