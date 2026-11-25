package approvals_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func openTestBundle(t *testing.T, dir string) *approvals.Bundle {
	t.Helper()

	b, err := approvals.OpenBundle(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := b.Close(); err != nil {
			t.Error(err)
		}
	})

	return b
}

// A rebind lock another hep holds makes SetPolicy refuse and leaves the
// manifest alone.
func TestSetPolicyRefusesWhileAnotherHepRebinds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")

	if err := os.WriteFile(path, []byte(bundleManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, ".manifest.json.hep-lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	b := openTestBundle(t, dir)

	if err := b.SetPolicy("5f0e8d2c-1b3a-4c7d-9e6f-a1b2c3d4e5f6"); !errors.Is(err, approvals.ErrBundle) {
		t.Fatalf("SetPolicy under another hep's lock = %v; want ErrBundle", err)
	}

	got, err := os.ReadFile(path) //nolint:gosec // G304: the test's own bundle.
	if err != nil || string(got) != bundleManifest {
		t.Fatalf("manifest.json = %q, %v; want it untouched", got, err)
	}
}

// Two heps binding one bundle to different policies at once: exactly one
// wins, the other refuses.
func TestSetPolicyCompetingBindsOneWins(t *testing.T) {
	t.Parallel()

	policies := [2]string{"5f0e8d2c-1b3a-4c7d-9e6f-a1b2c3d4e5f6", "6a1f9e3d-2c4b-4d8e-8f70-b2c3d4e5f6a7"}

	for range 200 {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(bundleManifest), 0o600); err != nil {
			t.Fatal(err)
		}

		bundles := [2]*approvals.Bundle{openTestBundle(t, dir), openTestBundle(t, dir)}

		var (
			errs  [2]error
			start sync.WaitGroup
			done  sync.WaitGroup
		)

		start.Add(1)

		for i := range bundles {
			done.Go(func() {
				start.Wait()

				errs[i] = bundles[i].SetPolicy(policies[i])
			})
		}

		start.Done()
		done.Wait()

		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("competing binds = %v, %v; want exactly one refusal", errs[0], errs[1])
		}
	}
}
