package cli_test

import (
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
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
	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")

	done := make(chan int, 1)
	finishedEarly := false

	f.confirmAfter(func() {
		go func() {
			_, _, code := f.run("", "gateway", "install", "--yes", "--harness", "pi")
			done <- code
		}()

		select {
		case <-done:
			finishedEarly = true
		case <-time.After(300 * time.Millisecond):
		}
	})
	f.mustRun("", "gateway", "install", "--harness", "claude-code")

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
	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")

	mine := "{\n  \"theme\": \"light\"\n}\n"

	f.confirmAfter(func() { f.write(claudeSettings, mine) })

	_, stderr, code := f.run("", "gateway", "install", "--harness", "claude-code")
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
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")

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

	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")

	gatewayDir := f.path(".config/hep/gateway")

	f.confirmAfter(func() {
		f.chmod(gatewayDir, 0o500)
	})

	if _, _, code := f.run("", "gateway", "install", "--harness", "claude-code"); code == 0 {
		t.Fatal("install succeeded without a writable manifest")
	}

	f.chmod(gatewayDir, 0o700)

	if f.read(claudeSettings) != before[claudeSettings] {
		t.Fatal("install changed a file it could not record")
	}

	f.noTerminal()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")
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

	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")

	credentialsDir := f.path(".config/hep/credentials")

	// OpenCode's configuration is written first; its key file then fails.
	f.confirmAfter(func() {
		if err := os.MkdirAll(credentialsDir, 0o700); err != nil {
			t.Error(err)
		}

		f.chmod(credentialsDir, 0o500)
	})

	if _, _, code := f.run("", "gateway", "install", "--allow-file-storage", "--harness", "opencode"); code == 0 {
		t.Fatal("install succeeded without a writable credentials directory")
	}

	f.chmod(credentialsDir, 0o700)

	f.noTerminal()
	f.mustRun("", "gateway", "install", "--yes", "--allow-file-storage", "--harness", "opencode")
	f.mustRun("", "gateway", "uninstall", "--yes")

	assertSame(t, before, withoutManifest(f.snapshot()), "uninstall after a failed write")
}

// TestGatewayKeyChangeLeavesNoCopies: changing OpenCode's key never backs up
// the old one, and uninstall --logout leaves no key anywhere.
func TestGatewayKeyChangeLeavesNoCopies(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".config/opencode/opencode.json", "{\n  \"theme\": \"tokyonight\"\n}\n")

	install := []string{"gateway", "install", "--yes", "--key-stdin", "--allow-file-storage", "--harness", "opencode"}
	f.mustRun(testKey, install...)
	f.mustRun(testKey2, install...)
	f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	for rel, body := range f.snapshot() {
		if strings.Contains(body, testKey) || strings.Contains(body, testKey2) {
			t.Fatalf("%s holds a key after uninstall --logout", rel)
		}

		if strings.Contains(rel, ".hep-backup-") {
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

	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "claude-code")
	qa := f.read(claudeSettings)

	for _, force := range []bool{false, true} {
		args := []string{"gateway", "install", "--env", "prod", "--yes", "--key-stdin", "--harness", "claude-code"}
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

	f.mustRun(testKey, "gateway", "install", "--env", "prod", "--yes", "--key-stdin", "--harness", "claude-code")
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

	stdout := f.mustRun(testKey, "gateway", "install", "--dry-run", "--key-stdin", "--harness", "omp")

	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")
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
	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")

	dir, manifest := f.path(".config/hep/gateway"), f.path(".config/hep/gateway/install.json")

	f.chmod(dir, 0o755)
	f.chmod(manifest, 0o644)

	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp")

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
	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--make-default", "--harness", "codex")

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
	f.mustRun(testKey, "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")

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

	if stdout := f.mustRun(
		"",
		"gateway",
		"install",
		"--yes",
		"--harness",
		"omp",
	); !strings.Contains(
		stdout,
		"up to date",
	) {
		t.Fatalf("re-run = %q", stdout)
	}

	if gotInode, gotModified := stat(); gotInode != inode || !gotModified.Equal(modified) {
		t.Fatal("an identical re-run rewrote the manifest")
	}
}
