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

// TestSettleWaitsForSync: a landed write whose directory still cannot be
// synced stays pending at the next load, with its backup, and settles once
// the sync succeeds.
func TestSettleWaitsForSync(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	home := t.TempDir()
	file := filepath.Join(home, "settings.json")

	if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	items := []Item{
		{File: file, Kind: KindJSON, Path: []string{"apiKeyHelper"}, Value: []byte(`"helper"`), Mode: 0o600},
	}
	dir := applyFailingSync(t, file, items, 2)

	failSync(t, home, 1)

	manifest, err := loadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := manifest.Installs["qa/test"].Files[file]
	if record == nil || record.Pending == nil || record.Pending.Next == nil {
		t.Fatalf("an unsynced write settled: %+v", record)
	}

	if _, err := os.Stat(record.Pending.Next.Backup); err != nil {
		t.Fatalf("the backup is gone: %v", err)
	}

	syncDir = syncDirectory

	if manifest, err = loadManifest(dir); err != nil {
		t.Fatal(err)
	}

	if record = manifest.Installs["qa/test"].Files[file]; record == nil || record.Pending != nil {
		t.Fatalf("a synced write did not settle: %+v", record)
	}
}

// TestAliasReinstallKeepsOneRecord: a re-run that reaches the installed file
// through a symlinked directory journals against the existing record, so a
// write that is not yet durable never leaves two records for one file.
func TestAliasReinstallKeepsOneRecord(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	home := t.TempDir()
	target := filepath.Join(home, "real")

	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(home, "alias")); err != nil {
		t.Fatal(err)
	}

	file, alias := filepath.Join(target, "settings.json"), filepath.Join(home, "alias", "settings.json")
	if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "hep")
	install := &Install{Harness: "test", Env: "qa", Files: map[string]*FileRecord{}}
	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{"qa/test": install}}

	item := func(path, value string) []Item {
		return []Item{{File: path, Kind: KindJSON, Path: []string{"apiKeyHelper"}, Value: []byte(value), Mode: 0o600}}
	}

	out, err := planInstall(nil, item(file, `"one"`), false)
	if err != nil {
		t.Fatal(err)
	}

	if err = manifest.applyChanges(dir, install, out.changes, time.Now()); err != nil {
		t.Fatal(err)
	}

	install.Files = out.records

	if err = manifest.save(dir); err != nil {
		t.Fatal(err)
	}

	if out, err = planInstall(install, item(alias, `"two"`), false); err != nil {
		t.Fatal(err)
	}

	failSync(t, target, 1)

	if err = manifest.applyChanges(dir, install, out.changes, time.Now()); !errors.Is(err, errNotDurable) {
		t.Fatalf("apply with a failing sync = %v", err)
	}

	syncDir = syncDirectory

	loaded, err := loadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	files := loaded.Installs["qa/test"].Files
	if len(files) != 1 || files[alias] == nil || files[alias].Backup == "" {
		t.Fatalf("records after an alias re-run: %+v", files)
	}
}
