package gateway

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// failSync makes syncDir fail for dir from its nth call on, until the test
// ends. Tests that use it cannot run in parallel.
func failSync(t *testing.T, dir string, nth int) {
	t.Helper()

	calls := 0

	syncDir = func(d string) error {
		if d == dir {
			calls++
			if calls >= nth {
				return errors.New("injected sync failure")
			}
		}

		return syncDirectory(d)
	}

	t.Cleanup(func() { syncDir = syncDirectory })
}

// applyFailingSync installs items with the directory of file failing its
// nth sync, and returns the manifest directory.
func applyFailingSync(t *testing.T, file string, items []Item, nth int) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "hep")

	out, err := planInstall(nil, items, false)
	if err != nil {
		t.Fatal(err)
	}

	install := &Install{Harness: "test", Env: "qa", Files: map[string]*FileRecord{}}
	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{"qa/test": install}}

	failSync(t, filepath.Dir(file), nth)

	err = manifest.applyChanges(dir, install, out.changes, time.Now())
	if !errors.Is(err, errNotDurable) {
		t.Fatalf("apply with a failing directory sync = %v", err)
	}

	syncDir = syncDirectory

	return dir
}

// TestUnsyncedWriteStaysPending: a write that landed but whose directory
// could not be synced stays pending, so the next load records it as hep's
// and keeps the original's backup.
func TestUnsyncedWriteStaysPending(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	home := t.TempDir()
	file := filepath.Join(home, "settings.json")
	original := []byte("{\n  \"theme\": \"dark\"\n}\n")

	if err := os.WriteFile(file, original, 0o600); err != nil {
		t.Fatal(err)
	}

	items := []Item{
		{File: file, Kind: KindJSON, Path: []string{"apiKeyHelper"}, Value: []byte(`"helper"`), Mode: 0o600},
	}

	// The backup's sync is the first of the directory; the write's, second.
	dir := applyFailingSync(t, file, items, 2)

	manifest, err := loadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := manifest.Installs["qa/test"].Files[file]
	if record == nil || record.Pending != nil || len(record.Values) != 1 || record.Backup == "" {
		t.Fatalf("the landed write was not recorded: %+v", record)
	}

	if backup, err := os.ReadFile(record.Backup); err != nil || string(backup) != string(original) {
		t.Fatalf("the original's backup is gone: %v", err)
	}
}

// TestUnsyncedKeyFileStaysPending: OpenCode's key file is durable (its
// directory synced) before hep records it as written.
func TestUnsyncedKeyFileStaysPending(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	credentials := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(credentials, "opencode-hep-qa.key")
	items := []Item{{File: file, Kind: KindFile, Value: []byte("hep-v1-secret"), Mode: 0o600, Secret: true}}

	dir := applyFailingSync(t, file, items, 1)

	body, err := os.ReadFile(manifestPath(dir))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), `"pending"`) {
		t.Fatalf("the unsynced key file is not pending:\n%s", body)
	}
}
