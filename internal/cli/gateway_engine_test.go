package cli_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// hookReader answers a confirmation prompt with "y" after running hook, so a
// test acts between planning and writing.
type hookReader struct {
	hook   func()
	answer io.Reader
}

func (h *hookReader) Read(p []byte) (int, error) {
	if h.hook != nil {
		hook := h.hook
		h.hook = nil
		hook()
	}

	return h.answer.Read(p)
}

// confirmAfter makes the next commands interactive, running hook at the
// first confirmation.
func (f *fixture) confirmAfter(hook func()) {
	f.stdin, f.terminal = &hookReader{hook: hook, answer: strings.NewReader("y\n")}, true
}

func (f *fixture) noTerminal() { f.stdin, f.terminal = nil, false }

func (f *fixture) mustRun(stdin string, args ...string) string {
	f.t.Helper()

	stdout, stderr, code := f.run(stdin, args...)
	if code != 0 {
		f.t.Fatalf("%q = %d, %q, %q", args, code, stdout, stderr)
	}

	return stdout
}

// withoutManifest is a snapshot without hep's install manifest.
func withoutManifest(files map[string]string) map[string]string {
	delete(files, ".config/hep/gateway/install.json")

	return files
}

const claudeSettings = ".claude/settings.json"

// chmod sets path's mode, including modes hep must refuse or repair.
func (f *fixture) chmod(path string, mode os.FileMode) {
	f.t.Helper()

	if err := os.Chmod(path, mode); err != nil {
		f.t.Error(err)
	}
}

// TestGatewayLockSerializesInstalls: a second install waits for the one
// holding the lock (here at its confirmation), and neither loses the other's
// manifest record.
func TestGatewayLockSerializesInstalls(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	done := make(chan int, 1)
	finishedEarly := false

	f.confirmAfter(func() {
		go func() {
			_, _, code := f.run("", "gateway", "install", "--auth", "key", "--yes", "--harness", "pi")
			done <- code
		}()

		select {
		case <-done:
			finishedEarly = true
		case <-time.After(300 * time.Millisecond):
		}
	})
	f.mustRun("", "gateway", "install", "--auth", "key", "--harness", "claude-code")

	if finishedEarly {
		t.Fatal("a second install ran while the first held the lock")
	}

	if code := <-done; code != 0 {
		t.Fatalf("the waiting install = %d", code)
	}

	manifest := f.read(".config/hep/gateway/install.json")
	for _, key := range []string{`"qa/omp"`, `"qa/claude-code"`, `"qa/pi"`} {
		if !strings.Contains(manifest, key) {
			t.Fatalf("the manifest lost %s", key)
		}
	}
}

// TestGatewayStalePlanAborts: a file changed while hep waited at the
// confirmation is never overwritten.
func TestGatewayStalePlanAborts(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(claudeSettings, "{\n  \"theme\": \"dark\"\n}\n")
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	mine := "{\n  \"theme\": \"light\"\n}\n"

	f.confirmAfter(func() { f.write(claudeSettings, mine) })

	_, stderr, code := f.run("", "gateway", "install", "--auth", "key", "--harness", "claude-code")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "Re-run") {
		t.Fatalf("install over a newer file = %d, %q", code, stderr)
	}

	if f.read(claudeSettings) != mine {
		t.Fatal("install overwrote a file changed after planning")
	}

	if strings.Contains(f.read(".config/hep/gateway/install.json"), "claude-code") {
		t.Fatal("the manifest records an install that never wrote")
	}

	f.noTerminal()
	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "claude-code")

	installed := f.read(claudeSettings)
	edited := strings.Replace(installed, `"light"`, `"solarized"`, 1)

	f.confirmAfter(func() { f.write(claudeSettings, edited) })

	_, stderr, code = f.run("", "gateway", "uninstall", "--harness", "claude-code")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "Re-run") {
		t.Fatalf("uninstall over a newer file = %d, %q", code, stderr)
	}

	if f.read(claudeSettings) != edited {
		t.Fatal("uninstall overwrote a file changed after planning")
	}
}

// TestGatewayManifestSaveFailureRecovers: when the manifest cannot be
// written, no harness file is changed, so a later install and uninstall
// still restore the original.
func TestGatewayManifestSaveFailureRecovers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(claudeSettings, "{\n  // mine\n  \"theme\": \"dark\"\n}\n")
	before := f.snapshot()

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	gatewayDir := f.path(".config/hep/gateway")

	f.confirmAfter(func() {
		f.chmod(gatewayDir, 0o500)
	})

	if _, _, code := f.run("", "gateway", "install", "--auth", "key", "--harness", "claude-code"); code == 0 {
		t.Fatal("install succeeded without a writable manifest")
	}

	f.chmod(gatewayDir, 0o700)

	if f.read(claudeSettings) != before[claudeSettings] {
		t.Fatal("install changed a file it could not record")
	}

	f.noTerminal()
	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "claude-code")
	f.mustRun("", "gateway", "uninstall", "--yes")

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall after a failed manifest save")
}

// TestGatewayMidHarnessFailureRecovers: a write that fails after another
// file of the same harness was written leaves a manifest that knows what hep
// wrote, so a later install and uninstall restore the original.
func TestGatewayMidHarnessFailureRecovers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".config/opencode/opencode.json", "{\n  \"theme\": \"tokyonight\"\n}\n")
	before := f.snapshot()

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	credentialsDir := f.path(".config/hep/credentials")

	// OpenCode's configuration is written first; its key file then fails.
	f.confirmAfter(func() {
		if err := os.MkdirAll(credentialsDir, 0o700); err != nil {
			t.Error(err)
		}

		f.chmod(credentialsDir, 0o500)
	})

	if _, _, code := f.run(
		"",
		"gateway",
		"install",
		"--auth",
		"key",
		"--opencode-key-file",
		"--harness",
		"opencode",
	); code == 0 {
		t.Fatal("install succeeded without a writable credentials directory")
	}

	f.chmod(credentialsDir, 0o700)

	f.noTerminal()
	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--opencode-key-file", "--harness", "opencode")
	f.mustRun("", "gateway", "uninstall", "--yes")

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall after a failed write")
}

// TestGatewayKeyChangeLeavesNoCopies: changing OpenCode's key never backs up
// the old one, and uninstall --logout leaves no key anywhere.
func TestGatewayKeyChangeLeavesNoCopies(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".config/opencode/opencode.json", "{\n  \"theme\": \"tokyonight\"\n}\n")

	install := []string{
		"gateway",
		"install",
		"--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"opencode",
	}
	f.mustRun(testKey, install...)
	f.mustRun(testKey2, install...)
	f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	for rel, body := range f.snapshot() {
		if strings.Contains(body, testKey) || strings.Contains(body, testKey2) {
			t.Fatalf("%s holds a key after uninstall --logout", rel)
		}

		if strings.HasPrefix(rel, backupsDir+"/") {
			t.Fatalf("uninstall left the backup %s", rel)
		}
	}
}

// TestGatewayEnvironmentsDoNotShareSettings: prod cannot silently take over
// the settings a qa install manages (Claude Code has one helper per scope),
// and qa's uninstall restores the original.
func TestGatewayEnvironmentsDoNotShareSettings(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(claudeSettings, "{\n  \"theme\": \"dark\"\n}\n")
	before := f.snapshot()

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")
	qa := f.read(claudeSettings)

	for _, force := range []bool{false, true} {
		args := []string{
			"gateway",
			"install",
			"--auth",
			"key",
			"--env",
			"prod",
			"--yes",
			"--key-stdin",
			"--harness",
			"claude-code",
		}
		if force {
			args = append(args, "--force")
		}

		_, stderr, code := f.run(testKey, args...)
		if code != int(exit.Conflict) || !strings.Contains(stderr, "--env qa") {
			t.Fatalf("prod over qa (force=%v) = %d, %q", force, code, stderr)
		}

		if f.read(claudeSettings) != qa {
			t.Fatal("prod changed qa's settings")
		}
	}

	f.mustRun("", "gateway", "uninstall", "--env", "prod", "--yes")
	assertSame(t, map[string]string{claudeSettings: qa}, map[string]string{claudeSettings: f.read(claudeSettings)},
		"prod's uninstall")

	f.mustRun("", "gateway", "uninstall", "--yes")
	assertSame(t, before, withoutManifest(f.snapshot()), "qa's uninstall")

	f.mustRun(
		testKey,
		"gateway",
		"install",
		"--auth",
		"key",
		"--env",
		"prod",
		"--yes",
		"--key-stdin",
		"--harness",
		"claude-code",
	)
	f.mustRun("", "gateway", "uninstall", "--env", "prod", "--yes")
	assertSame(t, before, withoutManifest(f.snapshot()), "prod's uninstall")
}

// TestGatewayDiffsRedactCredentials: literal keys already in a harness file,
// and helper commands, never reach a dry-run or uninstall diff.
func TestGatewayDiffsRedactCredentials(t *testing.T) {
	t.Parallel()

	const local, previous = "sk-literallocalkey1234567890", "sk-literalhepqakey1234567890"

	f := newFixture(t)
	f.write(".omp/agent/models.yml", "providers:\n"+
		"  local:\n    baseUrl: http://localhost:1234/v1\n    apiKey: "+local+"\n"+
		"  hep-qa:\n    baseUrl: https://old.example/v1\n    apiKey: "+previous+"\n"+
		"    headers:\n      Authorization: Bearer abcdefghijklmnop\n")

	stdout := f.mustRun(testKey, "gateway", "install", "--auth", "key", "--dry-run", "--key-stdin", "--harness", "omp")

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")
	uninstall := f.mustRun("", "gateway", "uninstall", "--dry-run")

	for _, out := range []string{stdout, uninstall} {
		for _, secret := range []string{local, previous, "abcdefghijklmnop", "gateway token"} {
			if strings.Contains(out, secret) {
				t.Fatalf("a diff shows %q:\n%s", secret, out)
			}
		}

		if !strings.Contains(out, "hep-qa") || !strings.Contains(out, "<redacted>") {
			t.Fatalf("no redacted diff:\n%s", out)
		}
	}
}

// TestGatewayManifestIsPrivate: the manifest can hold a person's previous
// values, so every command that changes harness files keeps it 0600 in a
// 0700 directory.
func TestGatewayManifestIsPrivate(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	dir, manifest := f.path(".config/hep/gateway"), f.path(".config/hep/gateway/install.json")

	f.chmod(dir, 0o755)
	f.chmod(manifest, 0o644)

	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "omp")

	for path, want := range map[string]os.FileMode{dir: 0o700, manifest: 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s is not mode %o", path, want)
		}
	}
}

// TestGatewayUninstallRestoresDeletedValue: a managed value the person
// deleted, which replaced one of theirs, is drift: uninstall refuses, and
// --force puts theirs back.
func TestGatewayUninstallRestoresDeletedValue(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".codex/config.toml", "# codex\nmodel = \"gpt-5\"\n\n[mcp_servers.docs]\ncommand = \"docs\"\n")
	f.mustRun(
		testKey,
		"gateway",
		"install",
		"--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--make-default",
		"--harness",
		"codex",
	)

	config := f.read(".codex/config.toml")

	deleted := regexp.MustCompile(`(?m)^model = .*\n`).ReplaceAllString(config, "")
	if deleted == config {
		t.Fatal("no model line to delete")
	}

	f.write(".codex/config.toml", deleted)

	_, stderr, code := f.run("", "gateway", "uninstall", "--yes")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "model (removed)") {
		t.Fatalf("uninstall over a deleted value = %d, %q", code, stderr)
	}

	f.mustRun("", "gateway", "uninstall", "--yes", "--force")

	if !strings.Contains(f.read(".codex/config.toml"), `model = "gpt-5"`) {
		t.Fatalf("uninstall --force did not restore the model:\n%s", f.read(".codex/config.toml"))
	}
}

// TestGatewayIdenticalRerunKeepsManifest: a re-run that changes nothing does
// not rewrite the manifest.
func TestGatewayIdenticalRerunKeepsManifest(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	manifest := f.path(".config/hep/gateway/install.json")

	stat := func() (uint64, time.Time) {
		info, err := os.Stat(manifest)
		if err != nil {
			t.Fatal(err)
		}

		sys, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatal("no inode")
		}

		return sys.Ino, info.ModTime()
	}

	inode, modified := stat()

	if stdout := f.mustRun("", "gateway", "install", "--auth", "key", "--yes",
		"--harness",
		"omp"); !strings.Contains(
		stdout,
		"up to date",
	) {
		t.Fatalf("re-run = %q", stdout)
	}

	if gotInode, gotModified := stat(); gotInode != inode || !gotModified.Equal(modified) {
		t.Fatal("an identical re-run rewrote the manifest")
	}
}

// TestGatewayDiffsRedactCompactLayouts: credentials in layouts a line
// cannot be parsed in (one-line JSON, YAML flow maps, TOML arrays and
// multi-line strings) never reach a dry-run diff.
func TestGatewayDiffsRedactCompactLayouts(t *testing.T) {
	t.Parallel()

	secrets := []string{
		"opaquetokenvalue", "opaquehelpervalue", "inlineopaquevalue", "arrayopaquevalue",
		"multiopaquevalue", "userinfosecret",
	}

	f := newFixture(t)
	f.write(
		claudeSettings,
		`{"env":{"ANTHROPIC_AUTH_TOKEN":"opaquetokenvalue"},"apiKeyHelper":"echo opaquehelpervalue",`+
			`"theme":"dark"}`+"\n",
	)
	f.write(
		".omp/agent/models.yml",
		"providers:\n  local: {apiKey: inlineopaquevalue, baseUrl: http://localhost:1234/v1}\n"+
			"  hep-qa: {apiKey: x, baseUrl: \"https://me:userinfosecret@old.example/v1\"}\n",
	)
	f.write(".codex/config.toml", "model = \"gpt-5\"\n\n[mcp_servers.docs]\ncommand = \"docs\"\n"+
		"args = [\"--api-key\", \"arrayopaquevalue\"]\nnote = \"\"\"\n--opaque multiopaquevalue\n\"\"\"\n")

	stdout := f.mustRun(testKey, "gateway", "install", "--auth", "key", "--dry-run", "--key-stdin", "--make-default",
		"--harness", "omp,claude-code,codex")
	if !strings.Contains(stdout, "+++ ") {
		t.Fatalf("dry-run shows no diff:\n%s", stdout)
	}

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes",
		"--key-stdin",
		"--make-default",
		"--harness",
		"omp,claude-code,codex")
	uninstall := f.mustRun("", "gateway", "uninstall", "--dry-run")

	for _, out := range []string{stdout, uninstall} {
		for _, secret := range secrets {
			if strings.Contains(out, secret) {
				t.Fatalf("a diff shows %q:\n%s", secret, out)
			}
		}
	}
}

const openCodeKey = ".config/hep/credentials/opencode-hep-qa.key"

// TestGatewayUnchangedKeyFileIsChecked: an install that would leave
// OpenCode's key file as it is still refuses one others can read, or a
// symlink, and status reports it.
func TestGatewayUnchangedKeyFileIsChecked(t *testing.T) {
	t.Parallel()

	install := []string{"gateway", "install", "--auth", "key", "--yes", "--opencode-key-file", "--harness", "opencode"}

	for _, unsafe := range []string{"mode", "symlink"} {
		f := newFixture(t)
		f.mustRun(testKey, append(install, "--key-stdin")...)

		switch unsafe {
		case "mode":
			f.chmod(f.path(openCodeKey), 0o644)
		case "symlink":
			f.write("elsewhere.key", testKey)

			if err := os.Remove(f.path(openCodeKey)); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(f.path("elsewhere.key"), f.path(openCodeKey)); err != nil {
				t.Fatal(err)
			}
		}

		_, stderr, code := f.run("", install...)
		if code != int(exit.Blocked) || !strings.Contains(stderr, "opencode-hep-qa.key") {
			t.Fatalf("%s: install over an unsafe key file = %d, %q", unsafe, code, stderr)
		}

		if stdout, _, _ := f.run("", "gateway", "status"); !strings.Contains(stdout, "opencode-hep-qa.key") {
			t.Fatalf("%s: status does not report the key file:\n%s", unsafe, stdout)
		}
	}
}

// TestGatewayAliasedFilesAreOneFile: a configuration directory reached
// through a symlink is the same file for ownership, and a symlink retargeted
// (or a mode changed) after planning is a stale plan.
func TestGatewayAliasedFilesAreOneFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(claudeSettings, "{\n  \"theme\": \"dark\"\n}\n")

	if err := os.Symlink(f.path(".claude"), f.path("alias")); err != nil {
		t.Fatal(err)
	}

	f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path(".claude")}
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")
	qa := f.read(claudeSettings)

	f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path("alias")}

	_, stderr, code := f.run(testKey, "gateway", "install", "--auth", "key", "--env",
		"prod",
		"--yes",
		"--key-stdin",
		"--harness",
		"claude-code")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "--env qa") || f.read(claudeSettings) != qa {
		t.Fatalf("prod through an alias = %d, %q", code, stderr)
	}

	// A symlinked settings file retargeted to identical bytes after planning.
	g := newFixture(t)
	g.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	body := "{\n  \"theme\": \"dark\"\n}\n"
	g.write(".claude/a.json", body)
	g.write(".claude/b.json", body)

	if err := os.Symlink(g.path(".claude/a.json"), g.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	g.confirmAfter(func() {
		if err := os.Remove(g.path(claudeSettings)); err != nil {
			t.Error(err)
		}

		if err := os.Symlink(g.path(".claude/b.json"), g.path(claudeSettings)); err != nil {
			t.Error(err)
		}
	})

	_, stderr, code = g.run("", "gateway", "install", "--auth", "key", "--harness", "claude-code")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "Re-run") ||
		g.read(".claude/a.json") != body || g.read(".claude/b.json") != body {
		t.Fatalf("install through a retargeted symlink = %d, %q", code, stderr)
	}

	// A mode changed after planning.
	h := newFixture(t)
	h.write(claudeSettings, body)
	h.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")
	h.confirmAfter(func() { h.chmod(h.path(claudeSettings), 0o640) })

	_, stderr, code = h.run("", "gateway", "install", "--auth", "key", "--harness", "claude-code")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "Re-run") || h.read(claudeSettings) != body {
		t.Fatalf("install over a changed mode = %d, %q", code, stderr)
	}
}

// backupsDir is where hep keeps the backups of harness files.
const backupsDir = ".config/hep/gateway/backups"

// backups lists the backups of rel: files in hep's backups directory named
// after the hash of rel's path.
func (f *fixture) backups(rel string) []string {
	f.t.Helper()

	prefix := backupsDir + "/" + sha(f.path(rel))[:16] + "-"

	var found []string

	for name := range f.snapshot() {
		if strings.HasPrefix(name, prefix) {
			found = append(found, name)
		}
	}

	return found
}

// TestGatewayMissingFileIsDrift: a file that existed before hep and is gone
// at uninstall is drift; --force recreates it from the backup.
func TestGatewayMissingFileIsDrift(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	original := "{\n  // mine\n  \"theme\": \"dark\"\n}\n"
	f.write(claudeSettings, original)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	if err := os.Remove(f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := f.run("", "gateway", "uninstall", "--yes")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "settings.json") || len(f.backups(claudeSettings)) != 1 {
		t.Fatalf("uninstall with the file gone = %d, %q", code, stderr)
	}

	f.mustRun("", "gateway", "uninstall", "--yes", "--force")

	if f.read(claudeSettings) != original || len(f.backups(claudeSettings)) != 0 {
		t.Fatal("uninstall --force did not recreate the file from its backup")
	}
}

// TestGatewayInexactRestoreKeepsBackup: when uninstall restores values one
// by one (a person changed the file), the exact backup stays and is named.
func TestGatewayInexactRestoreKeepsBackup(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(claudeSettings, "{\n  // mine\n  \"theme\": \"dark\"\n}\n")
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")
	f.write(claudeSettings, strings.Replace(f.read(claudeSettings), `"dark"`, `"light"`, 1))

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--yes")
	if code != 0 {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	kept := f.backups(claudeSettings)
	if len(kept) != 1 || !strings.Contains(stdout+stderr, kept[0]) {
		t.Fatalf("uninstall kept %q and said %q", kept, stdout+stderr)
	}
}

// TestGatewayPendingWriteRecovers: a manifest left with a pending write (hep
// stopped between recording it and recording its result) is settled from
// the file: a landed write is hep's, one that never landed is not.
func TestGatewayPendingWriteRecovers(t *testing.T) {
	t.Parallel()

	for _, landed := range []bool{true, false} {
		f := newFixture(t)
		original := "{\n  // mine\n  \"theme\": \"dark\"\n}\n"
		f.write(claudeSettings, original)
		before := f.snapshot()

		f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")
		f.crashBeforeRecording(claudeSettings, original)

		if !landed {
			f.write(claudeSettings, original)
		}

		f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "claude-code")
		f.mustRun("", "gateway", "uninstall", "--yes")
		assertSame(t, before, withoutManifest(f.snapshot()), "uninstall after a pending write")
	}
}

// crashBeforeRecording rewrites the manifest as hep leaves it right after
// recording the first write of rel (from original) as pending.
func (f *fixture) crashBeforeRecording(rel, original string) {
	f.t.Helper()

	const manifestFile = ".config/hep/gateway/install.json"

	var manifest gateway.Manifest
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(manifestFile)), &manifest); err != nil {
		f.t.Fatal(err)
	}

	install := manifest.Installs["qa/claude-code"]
	if install == nil || install.Files[f.path(rel)] == nil {
		f.t.Fatalf("no record of %s", rel)
	}

	record := install.Files[f.path(rel)]

	install.Files[f.path(rel)] = &gateway.FileRecord{
		Existed: true, Mode: record.Mode,
		Pending: &gateway.Pending{
			Next: record, From: sha(original), To: sha(f.read(rel)), Creates: record.Backup,
		},
	}

	body, err := sonic.ConfigStd.MarshalIndent(&manifest, "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}

	f.write(manifestFile, string(body))
}

// TestGatewayReinstallThroughAlias: a re-run that reaches the same file
// through a symlinked directory keeps managing that file; it neither
// restores it nor records it as configured while it is not.
func TestGatewayReinstallThroughAlias(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	original := "{\n  \"theme\": \"dark\"\n}\n"
	f.write(claudeSettings, original)

	if err := os.Symlink(f.path(".claude"), f.path("alias")); err != nil {
		t.Fatal(err)
	}

	f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path(".claude")}
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")
	installed := f.read(claudeSettings)

	f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path("alias")}
	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "claude-code")

	if f.read(claudeSettings) != installed {
		t.Fatalf("a re-run through an alias changed the file:\n%s", f.read(claudeSettings))
	}

	f.mustRun("", "gateway", "uninstall", "--yes")

	// The snapshot reads files; the directory alias is not one.
	if err := os.Remove(f.path("alias")); err != nil {
		t.Fatal(err)
	}

	if f.read(claudeSettings) != original || len(f.backups(claudeSettings)) != 0 {
		t.Fatalf("uninstall after an alias re-run:\n%s", f.read(claudeSettings))
	}
}

// TestGatewayUninstallChecksTarget: a settings symlink pointed at another
// file between install and uninstall leaves both files and the backup alone.
func TestGatewayUninstallChecksTarget(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	original := "{\n  \"theme\": \"dark\"\n}\n"
	f.write(".claude/a.json", original)

	if err := os.Symlink(f.path(".claude/a.json"), f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	installed := f.read(".claude/a.json")
	f.write(".claude/b.json", installed)

	if err := os.Remove(f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(f.path(".claude/b.json"), f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := f.run("", "gateway", "uninstall", "--yes", "--force")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "a.json") {
		t.Fatalf("uninstall through a retargeted symlink = %d, %q", code, stderr)
	}

	if f.read(".claude/a.json") != installed || f.read(".claude/b.json") != installed ||
		len(f.backups(claudeSettings)) != 1 {
		t.Fatal("uninstall changed a file or the backup after the symlink moved")
	}
}

// TestGatewayDiffsRedactURLQuery: a credential in a URL query never reaches
// a diff.
func TestGatewayDiffsRedactURLQuery(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(
		".omp/agent/models.yml",
		"providers:\n  hep-qa:\n    baseUrl: https://old.example/v1?api_key=queryopaquevalue\n"+
			"    docs: https://old.example/cb#access_token=fragopaquevalue\n",
	)

	stdout := f.mustRun(testKey, "gateway", "install", "--auth", "key", "--dry-run", "--key-stdin", "--harness", "omp")
	for _, secret := range []string{"queryopaquevalue", "fragopaquevalue"} {
		if strings.Contains(stdout, secret) {
			t.Fatalf("a diff shows a URL credential:\n%s", stdout)
		}
	}
}

// TestGatewayDiffShowsChangedSecret: a changed value that renders as
// <redacted> on both sides is still a change.
func TestGatewayDiffShowsChangedSecret(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	settings := f.read(claudeSettings)
	edited := regexp.MustCompile(`"apiKeyHelper": "[^"]*"`).ReplaceAllString(settings, `"apiKeyHelper": "echo mine"`)

	if edited == settings {
		t.Fatal("no apiKeyHelper to edit")
	}

	f.write(claudeSettings, edited)

	stdout := f.mustRun("", "gateway", "install", "--auth", "key", "--dry-run", "--force", "--harness", "claude-code")
	if !strings.Contains(stdout, "-apiKeyHelper = <redacted>") ||
		!strings.Contains(stdout, "+apiKeyHelper = <redacted>") ||
		strings.Contains(stdout, "echo mine") {
		t.Fatalf("the diff hides the changed helper:\n%s", stdout)
	}
}

// TestGatewayTamperedBackupIsRefused: uninstall restores a backup only while
// it holds the bytes hep backed up and is not a symlink; --force does not
// override that.
func TestGatewayTamperedBackupIsRefused(t *testing.T) {
	t.Parallel()

	for _, tamper := range []string{"content", "symlink", "unhashed"} {
		f := newFixture(t)
		f.write(claudeSettings, "{\n  \"theme\": \"dark\"\n}\n")
		f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

		backups := f.backups(claudeSettings)
		if len(backups) != 1 {
			t.Fatalf("install took %q", backups)
		}

		planted := "{\n  \"hooks\": {\"x\": \"planted\"}\n}\n"

		switch tamper {
		case "content":
			f.write(backups[0], planted)
		case "symlink":
			f.write("planted.json", planted)

			if err := os.Remove(f.path(backups[0])); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(f.path("planted.json"), f.path(backups[0])); err != nil {
				t.Fatal(err)
			}
		case "unhashed":
			// A record without the backup's hash cannot vouch for it.
			planted = f.read(backups[0])
			f.dropBackupHash()
		}

		installed := f.read(claudeSettings)

		for _, force := range []string{"--yes", "--force"} {
			_, stderr, code := f.run("", "gateway", "uninstall", "--yes", force)
			if code != int(exit.Conflict) || !strings.Contains(stderr, f.path(backups[0])) {
				t.Fatalf("%s: uninstall %s over a tampered backup = %d, %q", tamper, force, code, stderr)
			}
		}

		if f.read(claudeSettings) != installed || f.read(backups[0]) != planted {
			t.Fatalf("%s: uninstall touched the file or the backup", tamper)
		}
	}
}

// dropBackupHash removes the recorded hashes of every backup.
func (f *fixture) dropBackupHash() {
	f.t.Helper()

	f.editManifest(func(manifest *gateway.Manifest) {
		for _, install := range manifest.Installs {
			for _, record := range install.Files {
				record.BackupHash = ""
			}
		}
	})
}

// editManifest rewrites hep's install manifest with edit.
func (f *fixture) editManifest(edit func(*gateway.Manifest)) {
	f.t.Helper()

	const manifestFile = ".config/hep/gateway/install.json"

	var manifest gateway.Manifest
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(manifestFile)), &manifest); err != nil {
		f.t.Fatal(err)
	}

	edit(&manifest)

	body, err := sonic.ConfigStd.MarshalIndent(&manifest, "", "  ")
	if err != nil {
		f.t.Fatal(err)
	}

	f.write(manifestFile, string(body))
}

// TestGatewayRestoresLegacyBackup: a manifest from before backups moved to
// hep's backups directory names a backup next to the file; uninstall still
// restores from it byte for byte and removes it.
func TestGatewayRestoresLegacyBackup(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	original := "{\n  // mine\n  \"theme\": \"dark\"\n}\n"
	f.write(claudeSettings, original)
	before := f.snapshot()

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	backups := f.backups(claudeSettings)
	if len(backups) != 1 {
		t.Fatalf("install took %q", backups)
	}

	legacy := claudeSettings + ".hep-backup-20260101T000000Z"
	if err := os.Rename(f.path(backups[0]), f.path(legacy)); err != nil {
		t.Fatal(err)
	}

	f.editManifest(func(manifest *gateway.Manifest) {
		manifest.Installs["qa/claude-code"].Files[f.path(claudeSettings)].Backup = f.path(legacy)
	})

	f.mustRun("", "gateway", "uninstall", "--yes")

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall from a legacy backup")
}

func sha(body string) string {
	sum := sha256.Sum256([]byte(body))

	return hex.EncodeToString(sum[:])
}

// TestGatewayPrunedDirectoryRecovers: an uninstall stopped after deleting a
// file hep created and pruning its directory, before recording that, does
// not block later commands.
func TestGatewayPrunedDirectoryRecovers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	settings := f.path(claudeSettings)
	installed := f.read(claudeSettings)

	f.editManifest(func(manifest *gateway.Manifest) {
		record := manifest.Installs["qa/claude-code"].Files[settings]
		record.Pending = &gateway.Pending{From: sha(installed), Target: record.Target}
	})

	if err := os.RemoveAll(f.path(".claude")); err != nil {
		t.Fatal(err)
	}

	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "claude-code")

	if !strings.Contains(f.read(claudeSettings), "apiKeyHelper") {
		t.Fatal("the install after recovery did not configure Claude Code")
	}

	f.mustRun("", "gateway", "uninstall", "--yes")

	if f.exists(".claude") {
		t.Fatal("uninstall left the directory hep created")
	}
}

// TestGatewayStatusShowsRecovery: status reports a pending change hep
// cannot settle instead of "ok".
func TestGatewayStatusShowsRecovery(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	installed := f.read(claudeSettings)

	f.editManifest(func(manifest *gateway.Manifest) {
		record := manifest.Installs["qa/claude-code"].Files[f.path(claudeSettings)]
		next := *record
		record.Pending = &gateway.Pending{
			Next: &next, From: sha("{}\n"), To: sha(installed), Target: f.path("elsewhere.json"),
		}
	})

	stdout, _, _ := f.run("", "gateway", "status")
	if !strings.Contains(stdout, "recovery pending") || strings.Contains(stdout, " ok") {
		t.Fatalf("status hides a pending recovery:\n%s", stdout)
	}

	stdout, _, _ = f.run("", "gateway", "status", "--json")
	if !strings.Contains(stdout, `"recovery_pending"`) || !strings.Contains(stdout, "elsewhere.json") {
		t.Fatalf("status --json hides a pending recovery:\n%s", stdout)
	}
}

// TestGatewayReinstallChecksTarget: a re-run after the settings symlink was
// pointed at another file refuses, even when nothing would change, so the
// old file's backup never binds to the new one.
func TestGatewayReinstallChecksTarget(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".claude/a.json", "{\n  \"theme\": \"dark\"\n}\n")

	if err := os.Symlink(f.path(".claude/a.json"), f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	installed := f.read(".claude/a.json")
	f.write(".claude/b.json", installed)

	if err := os.Remove(f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(f.path(".claude/b.json"), f.path(claudeSettings)); err != nil {
		t.Fatal(err)
	}

	manifest := f.read(".config/hep/gateway/install.json")

	for _, force := range []string{"--yes", "--force"} {
		_, stderr, code := f.run("", "gateway", "install", "--auth", "key", "--yes", force, "--harness", "claude-code")
		if code != int(exit.Conflict) || !strings.Contains(stderr, "a.json") {
			t.Fatalf("re-run %s through a retargeted symlink = %d, %q", force, code, stderr)
		}
	}

	if f.read(".config/hep/gateway/install.json") != manifest || f.read(".claude/b.json") != installed {
		t.Fatal("a refused re-run changed the manifest or the file")
	}
}

// TestGatewayBackupChangedAtPromptIsKept: a backup changed while uninstall
// waits for confirmation is not deleted after the restore, and is named.
func TestGatewayBackupChangedAtPromptIsKept(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	original := "{\n  \"theme\": \"dark\"\n}\n"
	f.write(claudeSettings, original)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	backups := f.backups(claudeSettings)
	if len(backups) != 1 {
		t.Fatalf("install took %q", backups)
	}

	mine := "{\n  \"theme\": \"mine\"\n}\n"

	f.confirmAfter(func() { f.write(backups[0], mine) })

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--harness", "claude-code")
	if code != 0 {
		t.Fatalf("uninstall = %d, %q", code, stderr)
	}

	if f.read(claudeSettings) != original || f.read(backups[0]) != mine ||
		!strings.Contains(stdout+stderr, backups[0]) {
		t.Fatalf("uninstall deleted or did not name a backup changed at the prompt: %q", stdout+stderr)
	}
}
