package gateway

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// failSync makes syncDir fail for dir from its nth call on, until the test
// ends. Tests that use it cannot run in parallel. Directories compare with
// their symlinks resolved, as hep syncs them (macOS's temporary directory
// is under the /var symlink).
func failSync(t *testing.T, dir string, nth int) {
	t.Helper()

	calls := 0
	dir = realDir(dir)

	syncDir = func(d string) error {
		if realDir(d) == dir {
			calls++
			if calls >= nth {
				return errors.New("injected sync failure")
			}
		}

		return syncDirectory(d)
	}

	t.Cleanup(func() { syncDir = syncDirectory })
}

// realDir is dir with its symlinks resolved, or dir when it cannot be.
func realDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}

	return dir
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

	install := &Install{Product: ProductGateway, Harness: "test", Env: "qa", Files: map[string]*FileRecord{}}
	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{"gateway/qa/test": install}}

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

	// The backup syncs hep's backups directory; the write, the file's.
	dir := applyFailingSync(t, file, items, 1)

	manifest, err := loadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := manifest.Installs["gateway/qa/test"].Files[file]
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
	dir := applyFailingSync(t, file, items, 1)

	failSync(t, home, 1)

	manifest, err := loadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := manifest.Installs["gateway/qa/test"].Files[file]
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

	if record = manifest.Installs["gateway/qa/test"].Files[file]; record == nil || record.Pending != nil {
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
	install := &Install{Product: ProductGateway, Harness: "test", Env: "qa", Files: map[string]*FileRecord{}}
	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{"gateway/qa/test": install}}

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

	files := loaded.Installs["gateway/qa/test"].Files
	if len(files) != 1 || files[alias] == nil || files[alias].Backup == "" {
		t.Fatalf("records after an alias re-run: %+v", files)
	}
}

// claudeService is a Service over a fixture home with Claude Code's
// settings holding original, and the install request for it.
func claudeService(t *testing.T, original string) (*Service, InstallRequest, string) {
	t.Helper()

	home := t.TempDir()
	settings := filepath.Join(home, ".claude", "settings.json")

	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(settings, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	harness, _ := LookupHarness("claude-code")

	profile, err := LookupProfile("qa")
	if err != nil {
		t.Fatal(err)
	}

	service := &Service{
		Source: config.Source{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config")},
		Dir: filepath.Join(
			home,
			".config",
			"hep",
		),
		Now:  time.Now,
		Self: placeHep(t, privateTestDir(t), "opt/hep/bin/hep"),
	}
	request := InstallRequest{
		Product: ProductGateway, Profile: profile, Auth: AuthKey, Scope: ScopeUser,
		Harnesses: []Detected{{Harness: harness, Found: true, Known: true}},
	}

	return service, request, settings
}

// locked runs fn under the service's lock.
func locked(t *testing.T, service *Service, fn func() error) error {
	t.Helper()

	unlock, err := service.Lock()
	if err != nil {
		t.Fatal(err)
	}

	defer unlock()

	return fn()
}

func (s *Service) install(request InstallRequest) error {
	plan, err := s.PlanInstall(context.Background(), request)
	if err != nil {
		return err
	}

	return s.Apply(plan)
}

func (s *Service) uninstall(profile Profile) error {
	plan, err := s.PlanUninstall(ProductGateway, profile, nil, false)
	if err != nil {
		return err
	}

	return s.ApplyUninstall(plan)
}

// TestRetryWhileUnsyncedIsRefused: while an earlier write still cannot be
// made durable, an install refuses rather than taking hep's values for the
// original; once it can, install and uninstall restore the original.
func TestRetryWhileUnsyncedIsRefused(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	original := "{\n  \"theme\": \"dark\"\n}\n"
	service, request, settings := claudeService(t, original)

	// The backup syncs hep's backups directory; the write, the file's.
	failSync(t, filepath.Dir(settings), 1)

	if err := locked(t, service, func() error { return service.install(request) }); !errors.Is(err, errNotDurable) {
		t.Fatalf("install with a failing sync = %v", err)
	}

	failSync(t, filepath.Dir(settings), 1)

	if err := locked(t, service, func() error { return service.install(request) }); exit.CodeOf(err) != exit.Blocked {
		t.Fatalf("a retry while the write is not durable = %v", err)
	}

	syncDir = syncDirectory

	if err := locked(t, service, func() error { return service.install(request) }); err != nil {
		t.Fatal(err)
	}

	if err := locked(t, service, func() error { return service.uninstall(request.Profile) }); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G304: the test's own fixture file.
	if body, err := os.ReadFile(settings); err != nil || string(body) != original {
		t.Fatalf("uninstall after the retry left %q", body)
	}
}

// TestSettleChecksTarget: a pending write is settled only against the file
// it was written to; a path that now resolves elsewhere stays pending.
func TestSettleChecksTarget(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	home := t.TempDir()
	first, second, file := filepath.Join(
		home,
		"a.json",
	), filepath.Join(
		home,
		"b.json",
	), filepath.Join(
		home,
		"settings.json",
	)

	if err := os.WriteFile(first, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(first, file); err != nil {
		t.Fatal(err)
	}

	items := []Item{
		{File: file, Kind: KindJSON, Path: []string{"apiKeyHelper"}, Value: []byte(`"helper"`), Mode: 0o600},
	}
	dir := applyFailingSync(t, file, items, 1)

	written, err := os.ReadFile(first) //nolint:gosec // G304: the test's own fixture file.
	if err != nil {
		t.Fatal(err)
	}

	if err = os.WriteFile(second, written, 0o600); err != nil { //nolint:gosec // G703: the test's own fixture file.
		t.Fatal(err)
	}

	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}

	if err = os.Symlink(second, file); err != nil {
		t.Fatal(err)
	}

	manifest, err := loadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	record := manifest.Installs["gateway/qa/test"].Files[file]
	if record == nil || record.Pending == nil || len(manifest.stuck) == 0 {
		t.Fatalf("a pending write settled against another file: %+v", record)
	}
}

// TestBackupCreatedElsewhereIsKept: a file another process creates at the
// backup's name before hep does is not hep's to delete.
func TestBackupCreatedElsewhereIsKept(t *testing.T) { //nolint:paralleltest // Replaces syncDir.
	home := t.TempDir()
	file := filepath.Join(home, "settings.json")

	if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	dir := filepath.Join(t.TempDir(), "hep")

	backup, err := backupName(dir, file, now)
	if err != nil {
		t.Fatal(err)
	}

	other := []byte("someone else's\n")

	// The pending record's save syncs the manifest directory between hep
	// choosing the backup's name and creating it.
	syncDir = func(d string) error {
		if realDir(d) == realDir(manifestDir(dir)) {
			if _, err := os.Lstat(backup); errors.Is(err, fs.ErrNotExist) {
				if err = os.WriteFile(backup, other, 0o600); err != nil {
					return err
				}
			}
		}

		return syncDirectory(d)
	}

	t.Cleanup(func() { syncDir = syncDirectory })

	items := []Item{
		{File: file, Kind: KindJSON, Path: []string{"apiKeyHelper"}, Value: []byte(`"helper"`), Mode: 0o600},
	}

	out, err := planInstall(nil, items, false)
	if err != nil {
		t.Fatal(err)
	}

	install := &Install{Product: ProductGateway, Harness: "test", Env: "qa", Files: map[string]*FileRecord{}}
	manifest := &Manifest{Version: manifestVersion, Installs: map[string]*Install{"gateway/qa/test": install}}

	if err = manifest.applyChanges(dir, install, out.changes, now); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("apply over a backup name taken meanwhile = %v", err)
	}

	//nolint:gosec // G304: the test's own fixture file.
	if body, err := os.ReadFile(backup); err != nil || string(body) != string(other) {
		t.Fatalf("hep deleted or changed a file it did not create: %v", err)
	}
}

// TestBackupNameEncodesPath: backups of files with one base name in
// different directories get distinct names in hep's backups directory, named
// after the file's base name with any byte that could mislead a terminal
// replaced.
func TestBackupNameEncodesPath(t *testing.T) {
	t.Parallel()

	home, dir := t.TempDir(), filepath.Join(t.TempDir(), "hep")
	now := time.Now()

	user, err := backupName(dir, filepath.Join(home, ".claude", "settings.json"), now)
	if err != nil {
		t.Fatal(err)
	}

	project, err := backupName(dir, filepath.Join(home, "project", ".claude", "settings.json"), now)
	if err != nil {
		t.Fatal(err)
	}

	odd, err := backupName(dir, filepath.Join(home, "set\x1b[2Jtings\n.json"), now)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{user, project, odd} {
		if filepath.Dir(name) != backupDir(dir) {
			t.Fatalf("%q is not in %s", name, backupDir(dir))
		}
	}

	if user == project || !strings.Contains(user, "-settings.json-") {
		t.Fatalf("backup names %q and %q", user, project)
	}

	if !strings.Contains(odd, "-set__2Jtings_.json-") {
		t.Fatalf("backup name %q", odd)
	}

	info, err := os.Lstat(backupDir(dir))
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("%s is not mode 0700", backupDir(dir))
	}
}

// TestOldManifestIsReset: a manifest of an earlier version is not read: hep
// starts from an empty one, flags it as discarded when it held installs, and
// a save replaces it.
func TestOldManifestIsReset(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		discarded  bool
	}{
		{"version 1", `{"version":1,"installs":{"qa/omp":` + manifestRecord + `}}}`, true},
		{"no version", `{"installs":{"gateway/qa/omp":` + manifestRecord + `,"product":"gateway"}}}`, true},
		{"version 2", `{"version":2,"installs":{"gateway/qa/omp":` + manifestRecord + `,"product":"gateway"}}}`, true},
		// Version 3 keyed omp installs without their profile.
		{"version 3", `{"version":3,"installs":{"gateway/qa/omp":` +
			strings.Replace(manifestRecord, `,"harness_profile":"default"`, "", 1) + `,"product":"gateway"}}}`, true},
		{"version 2 without installs", `{"version":2,"installs":{}}`, false},
		{"unreadable installs", `{"version":2,"installs":[1]}`, true},
	} {
		dir := writeManifest(t, tc.body)

		manifest, err := loadManifest(dir)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}

		if len(manifest.Installs) != 0 || manifest.Version != manifestVersion || manifest.discarded != tc.discarded {
			t.Fatalf("%s: loaded %d installs, version %d, discarded %v", tc.name, len(manifest.Installs),
				manifest.Version, manifest.discarded)
		}

		if err = manifest.save(dir); err != nil {
			t.Fatal(err)
		}

		if _, err = os.Stat(manifestPath(dir)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: saving the reset manifest left the old one (%v)", tc.name, err)
		}
	}
}

// TestNewerManifestIsRefused: a manifest a newer hep wrote is never set
// aside or replaced; the command stops and asks for an upgrade.
func TestNewerManifestIsRefused(t *testing.T) {
	t.Parallel()

	body := `{"version":` + strconv.Itoa(manifestVersion+1) + `,"installs":{"x":1}}`
	dir := writeManifest(t, body)

	if _, err := loadManifest(dir); err == nil || !strings.Contains(err.Error(), "upgrade hep") {
		t.Fatalf("load = %v", err)
	}

	if got, err := os.ReadFile(manifestPath(dir)); err != nil || string(got) != body {
		t.Fatalf("the newer manifest changed: %v", err)
	}
}

// TestManifestVersionFollowsWhatItHolds: version 4, which an older hep reads,
// unless the manifest has a skill receipt that hep would forget: Hermes's or
// OpenClaw's, or one skill and harness in two directories. Both versions
// load.
func TestManifestVersionFollowsWhatItHolds(t *testing.T) {
	t.Parallel()

	skill := func(harness, path string) Package {
		return Package{Kind: PackageSkill, Name: "pdf", Source: "s", Harness: harness, Path: path}
	}

	for _, tc := range []struct {
		name     string
		packages []Package
		version  int
	}{
		{"nothing", nil, 4},
		{"harnesses an older hep has", []Package{skill("claude-code", "/a"), skill("codex", "/c"), skill("cursor", "/c")}, 4},
		{"two directories", []Package{skill("claude-code", "/a"), skill("claude-code", "/b")}, 5},
		{"Hermes", []Package{skill("hermes", "/a")}, 5},
		{"OpenClaw", []Package{skill("openclaw", "/a")}, 5},
		{"nothing of it left", []Package{skill("claude-code", "/a")}, 4},
	} {
		dir := writeManifest(t, `{"version":4,"installs":{"registry/qa/agnthub":`+
			strings.Replace(manifestRecord, `"harness":"omp","harness_profile":"default"`, `"harness":"agnthub"`, 1)+
			`,"product":"registry"}}}`)

		for range 2 {
			manifest, err := loadManifest(dir)
			if err != nil || len(manifest.Installs) != 1 || manifest.discarded {
				t.Fatalf("%s: load = %v", tc.name, err)
			}

			manifest.Installs["registry/qa/agnthub"].Packages = tc.packages
			if err = manifest.save(dir); err != nil {
				t.Fatal(err)
			}

			body, err := os.ReadFile(manifestPath(dir))
			if err != nil || !strings.Contains(string(body), `"version": `+strconv.Itoa(tc.version)) {
				t.Errorf("%s: want version %d, %v:\n%s", tc.name, tc.version, err, body)
			}
		}
	}
}

// TestMalformedManifestKeyIsAnError: a manifest of this version with an
// install not keyed "<product>/<env>/<target>" (omp's naming its profile,
// no other harness naming one) is refused, never emptied.
func TestMalformedManifestKeyIsAnError(t *testing.T) {
	t.Parallel()

	version := strconv.Itoa(manifestVersion)

	for name, body := range map[string]string{
		"key without product": `{"version":` + version + `,"installs":{"qa/omp:default":` + manifestRecord + `}}}`,
		"key of another install": `{"version":` + version + `,"installs":{"hepm/qa/omp:default":` + manifestRecord +
			`,"product":"gateway"}}}`,
		"null install": `{"version":` + version + `,"installs":{"gateway/qa/omp:default":null}}`,
		"omp without a profile": `{"version":` + version + `,"installs":{"gateway/qa/omp":` +
			strings.Replace(manifestRecord, `,"harness_profile":"default"`, "", 1) + `,"product":"gateway"}}}`,
		"key of another profile": `{"version":` + version + `,"installs":{"gateway/qa/omp:work":` + manifestRecord +
			`,"product":"gateway"}}}`,
		"invalid profile": `{"version":` + version + `,"installs":{"gateway/qa/omp:Work":` +
			strings.Replace(manifestRecord, `"default"`, `"Work"`, 1) + `,"product":"gateway"}}}`,
		"profile of another harness": `{"version":` + version + `,"installs":{"gateway/qa/pi:default":` +
			strings.Replace(manifestRecord, `"harness":"omp"`, `"harness":"pi"`, 1) + `,"product":"gateway"}}}`,
	} {
		dir := writeManifest(t, body)

		if _, err := loadManifest(dir); err == nil || !strings.Contains(err.Error(), "not a valid install manifest") {
			t.Fatalf("%s: load = %v", name, err)
		}

		if got, err := os.ReadFile(manifestPath(dir)); err != nil || string(got) != body {
			t.Fatalf("%s: the manifest changed: %v", name, err)
		}
	}

	dir := writeManifest(t, `{"version":`+version+`,"installs":{"gateway/qa/omp:default":`+manifestRecord+
		`,"product":"gateway"}}}`)

	manifest, err := loadManifest(dir)
	if err != nil || len(manifest.Installs) != 1 || manifest.discarded {
		t.Fatalf("current manifest: %v", err)
	}
}

// manifestRecord is one install's record, without its closing brace and product.
const manifestRecord = `{"files":{"/x/settings.json":{"written":"h","values":[],"mode":384,` +
	`"existed":false,"pristine":true}},"harness":"omp","harness_profile":"default","env":"qa","auth":"key",` +
	`"installed_at":"2026-01-01T00:00:00Z","hep_version":"v0"`

// writeManifest writes body as the manifest of a new hep directory.
func writeManifest(t *testing.T, body string) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "hep")
	if err := privateManifestDir(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(manifestPath(dir), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return dir
}

// TestRemoveUnchanged: a file that changed since hep read it stays.
func TestRemoveUnchanged(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := removeUnchanged(path, []byte("read before")); !errors.Is(err, errStale) {
		t.Errorf("a changed file: %v", err)
	}

	if _, err := os.Stat(path); err != nil {
		t.Fatal("the changed file is gone")
	}

	// The second time it is already gone.
	for range 2 {
		if err := removeUnchanged(path, []byte("theirs")); err != nil {
			t.Errorf("an unchanged file: %v", err)
		}
	}
}
