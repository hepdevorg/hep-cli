package cli_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Review round 1 of PR #29 (security and code).

// TestGatewayRefreshSurvivesLostAnswer: when the refresh answer is lost
// after the issuer rotated the token, hep retries at once with the same
// token, gets the same successor (reuse grace), stores it, and later
// refreshes still work (no replay).
func TestGatewayRefreshSurvivesLostAnswer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")

	f.issuer.dropRefresh.Store(1)
	f.shift(14 * time.Minute)

	token, stderr, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != 0 || !f.issuer.validAccess("Bearer "+token) || f.issuer.refreshes.Load() != 2 ||
		!strings.Contains(f.session(), f.issuer.refreshToken()) {
		t.Fatalf("token after a lost answer = %d, %q (refreshes %d)", code, stderr, f.issuer.refreshes.Load())
	}

	f.shift(28 * time.Minute)

	if _, stderr, code = f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login"); code != 0 ||
		f.issuer.ended.Load() {
		t.Fatalf("the next refresh = %d, %q", code, stderr)
	}
}

// TestGatewayUninstallLogoutIssuerDown: with the issuer refusing to revoke,
// uninstall --logout still removes the files, the key and Pi's local
// sign-in, keeps hep's sign-in to retry, and says how.
func TestGatewayUninstallLogoutIssuerDown(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code,pi")
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")
	f.issuer.revokeStatus.Store(503)

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--yes", "--logout")
	if code != int(exit.Failure) || !strings.Contains(stdout+stderr, "hep gateway logout --env qa") {
		t.Fatalf("uninstall --logout with the issuer down = %d, %q, %q", code, stdout, stderr)
	}

	if f.storedKey() != "" || f.session() == "" || !f.ranMatching("auth logout hep-qa") ||
		f.exists(".pi/agent/extensions") || f.exists(".omp/agent/models.yml") {
		t.Fatalf("cleanup stopped at the revoke failure: key %v, session %v, ran %q", f.storedKey() != "",
			f.session() != "", *f.ran)
	}

	f.issuer.revokeStatus.Store(0)

	if stdout = f.mustRun("", "gateway", "logout"); !strings.Contains(stdout, "Signed out") || f.session() != "" {
		t.Fatalf("logout afterwards = %q", stdout)
	}
}

// TestGatewaySanitizesIssuerText: what the issuer and the extensions say is
// printed without control, format or bidi characters, and a user code
// that is not one is refused.
func TestGatewaySanitizesIssuerText(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	evil := "evil\u202e\x1b[31mname\u200b"
	f.issuer.subject.Store(&evil)

	stdout, _ := f.login("--json")
	if strings.ContainsAny(stdout, "\u202e\x1b\u200b") || !strings.Contains(stdout, "evil[31mname") {
		t.Fatalf("login printed %q", stdout)
	}

	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp")
	f.write(f.statusFile("omp", ".omp/agent/extensions/hepos-gateway-hep-qa"),
		`{"version":1,"signed_in":true,"subject":"u\u202e\u001b]0;x\u0007","updated_at":"t"}`)

	if text := f.mustRun("", "gateway", "status"); strings.ContainsAny(text, "\u202e\x1b\a") {
		t.Fatalf("status printed %q", text)
	}

	g := newFixture(t)
	code := "AB\x1b[2J"
	g.issuer.userCode.Store(&code)

	_, stderr, exitCode := g.run("", "gateway", "login")
	if exitCode == 0 || strings.Contains(stderr, "\x1b") || g.issuer.polls.Load() != 0 {
		t.Fatalf("login with a bad user code = %d, %q", exitCode, stderr)
	}
}

// TestGatewayLoginRefusesForeignVerificationPage: the approval page must be
// on the issuer's origin.
func TestGatewayLoginRefusesForeignVerificationPage(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	evil := "https://evil.example"
	f.issuer.verifyBase.Store(&evil)

	_, stderr, code := f.run("", "gateway", "login")
	if code == 0 || strings.Contains(stderr, "evil.example") || f.issuer.polls.Load() != 0 {
		t.Fatalf("login with a foreign approval page = %d, %q", code, stderr)
	}
}

// TestGatewayTokenRefusesOtherIssuer: a stored sign-in of another issuer
// is never refreshed there or here.
func TestGatewayTokenRefusesOtherIssuer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")

	name := credentials.Service + "/gateway-qa-session"
	f.ring.secrets[name] = strings.Replace(f.ring.secrets[name], `"issuer":"`+f.gateway.URL,
		`"issuer":"https://other.example`, 1)
	f.shift(14 * time.Minute)

	_, stderr, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "sign in again") || f.issuer.refreshes.Load() != 0 {
		t.Fatalf("token from another issuer's sign-in = %d, %q", code, stderr)
	}
}

// TestGatewayTokenLoginOnlyForHepHarnesses: harnesses that sign in
// themselves never get hep's sign-in.
func TestGatewayTokenLoginOnlyForHepHarnesses(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp")

	stdout, _, code := f.run("", "gateway", "token", "--harness", "omp", "--auth", "login")
	if code != int(exit.Usage) || stdout != "" {
		t.Fatalf("token for omp = %d, %q", code, stdout)
	}
}

// TestGatewayMixedModesOpenCode: a login-mode OpenCode next to key-mode
// installs is neither refused nor turned into key mode.
func TestGatewayMixedModesOpenCode(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "gateway", "install", "--yes", "--harness", "opencode")
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	if !f.exists(".config/opencode/plugins/hepos-gateway-hep-qa/index.ts") ||
		f.exists(".config/hep/credentials/opencode-hep-qa.key") {
		t.Fatal("the key-mode install changed the login-mode OpenCode")
	}

	var report struct {
		Stale bool `json:"opencode_key_stale"`
	}

	if err := sonic.Unmarshal(
		[]byte(f.mustRun("", "gateway", "status", "--json")),
		&report,
	); err != nil ||
		report.Stale {
		t.Fatalf("status calls a login-mode OpenCode's key file stale (%v)", err)
	}
}

// TestGatewayHelperNamesItsCredential: the helper asks for its credential
// by name, so a manifest a failed mode switch left saying login never
// hands a key-mode helper the sign-in.
func TestGatewayHelperNamesItsCredential(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "claude-code")

	if !strings.Contains(f.read(".claude/settings.json"), "--harness claude-code --env qa --auth key") {
		t.Fatal("the key-mode helper does not name its credential")
	}

	f.editManifest(func(manifest *gateway.Manifest) {
		manifest.Installs["qa/claude-code"].Auth = gateway.AuthLogin
		manifest.Installs["qa/claude-code"].SignIn = gateway.SignInHep
	})

	if key, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "key"); code != 0 ||
		key != testKey {
		t.Fatalf("the key-mode helper got another credential (%d)", code)
	}
}

// TestGatewayCodex166FileStore: Codex 0.166 has no credentials_store, so
// without an OS keyring login mode refuses it with an upgrade hint.
func TestGatewayCodex166FileStore(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.166.0"
	f.keyringDown = true

	_, stderr, code := f.run("", "gateway", "install", "--yes", "--allow-file-storage", "--harness", "codex")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "0.167") || f.exists(".codex/config.toml") {
		t.Fatalf("Codex 0.166 with file storage = %d, %q", code, stderr)
	}
}

// TestGatewayCodexGlobalCatalogRefused: a top-level model_catalog_json
// would hide the gateway's catalog in every profile.
func TestGatewayCodexGlobalCatalogRefused(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	original := "model_catalog_json = \"/opt/models.json\"\n"
	f.write(".codex/config.toml", original)

	_, stderr, code := f.run("", "gateway", "install", "--yes", "--harness", "codex")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "model_catalog_json") ||
		f.read(".codex/config.toml") != original {
		t.Fatalf("login mode over a global catalog = %d, %q", code, stderr)
	}
}

// TestGatewayPiLogoutUsesInstalledDir: Pi signs out in the agent directory
// it was installed in, whatever the environment says at uninstall.
func TestGatewayPiLogoutUsesInstalledDir(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"PI_CODING_AGENT_DIR": f.path("pi-a")}
	f.mustRun("", "gateway", "install", "--yes", "--harness", "pi")
	f.write("pi-a/auth.json", `{"hep-qa":{"type":"oauth","refresh":"rt-a"}}`)

	f.env = config.Source{"PI_CODING_AGENT_DIR": f.path("pi-b")}
	f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	if !f.ranMatching("PI_CODING_AGENT_DIR="+f.path("pi-a")+" ", "auth logout hep-qa") ||
		f.issuer.revokeForm.Load() == nil || f.issuer.revokeForm.Load().Get("token") != "rt-a" {
		t.Fatalf("Pi signed out elsewhere: %q", *f.ran)
	}
}

// TestGatewayLegacyProfileKeepsCodexTables: hep's old whole-file Codex
// profile that Codex added its [tui] table to migrates without a conflict
// and keeps Codex's table.
func TestGatewayLegacyProfileKeepsCodexTables(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "codex")

	profile := ".codex/hep-qa.config.toml"
	legacy := "# Written by `hep gateway install`; `codex --profile hep-qa` selects hepos Gateway (QA).\n" +
		"model_provider = \"hep-qa\"\nmodel = \"claude-opus-5.5\"\nweb_search = \"disabled\"\n"
	f.write(profile, legacy+"\n[tui]\nscreen_reader_detection_done = true\n")

	f.editManifest(func(manifest *gateway.Manifest) {
		record := manifest.Installs["qa/codex"].Files[f.path(profile)]
		record.Values = []gateway.ValueRecord{{Kind: gateway.KindFile, Hash: sha(legacy)}}
		record.Written = sha(legacy)
	})

	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "codex")

	got := f.read(profile)
	if strings.Contains(got, "# Written") || !strings.Contains(got, "[tui]") || !strings.Contains(got, "model = ") {
		t.Fatalf("the migrated profile:\n%s", got)
	}
}

// TestGatewayInstallSignsInAfterConfirm: a declined install signs nothing
// in.
func TestGatewayInstallSignsInAfterConfirm(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.terminal = true

	_, _, code := f.run("n\n", "gateway", "install", "--harness", "claude-code")
	if code != 0 || f.issuer.deviceForm.Load() != nil || f.session() != "" {
		t.Fatalf("a declined install signed in (%d)", code)
	}
}

// TestGatewayKeyFlagsNeedAuthKey: key flags without --auth key change
// nothing.
func TestGatewayKeyFlagsNeedAuthKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	before := f.snapshot()

	for _, flag := range []string{"--key-stdin", "--opencode-key-file"} {
		if _, stderr, code := f.run(testKey, "gateway", "install", "--yes", flag, "--harness", "omp"); code !=
			int(exit.Usage) || !strings.Contains(stderr, "--auth key") {
			t.Fatalf("%s without --auth key = %d, %q", flag, code, stderr)
		}
	}

	assertSame(t, before, f.snapshot(), "key flags without --auth key")
}

// TestGatewayEndedSignInIsDeleted: invalid_grant deletes hep's sign-in;
// status then says so.
func TestGatewayEndedSignInIsDeleted(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")
	f.issuer.ended.Store(true)
	f.shift(14 * time.Minute)

	if _, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login"); code !=
		int(exit.Auth) || f.session() != "" {
		t.Fatalf("token after the issuer ended the sign-in = %d (session kept: %v)", code, f.session() != "")
	}

	if text := f.mustRun("", "gateway", "status"); !strings.Contains(text, "not signed in") {
		t.Fatalf("status after the sign-in ended:\n%s", text)
	}
}

// TestGatewayShortSessionRefused: near the session's end the issuer issues
// tokens shorter than the helpers keep them; hep says to sign in again.
func TestGatewayShortSessionRefused(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.ttl.Store(300)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")

	stdout, stderr, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != int(exit.Auth) || stdout != "" || !strings.Contains(stderr, "ends at") {
		t.Fatalf("token near the session's end = %d, %q", code, stderr)
	}
}

// TestGatewaySignInRevokedOnLockError: a sign-in hep cannot store (here:
// the session lock fails) is revoked at once.
func TestGatewaySignInRevokedOnLockError(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	if err := os.MkdirAll(f.path(".config/hep/gateway/session-qa.lock"), 0o700); err != nil {
		t.Fatal(err)
	}

	if _, _, code := f.run("", "gateway", "login"); code == 0 || f.issuer.revokes.Load() != 1 ||
		f.issuer.revokeForm.Load().Get("token") != f.issuer.refreshToken() {
		t.Fatalf("login with a broken lock = %d, revokes %d", code, f.issuer.revokes.Load())
	}
}

// TestGatewayStatusFileBoundToDir: a status file from the extension in
// another directory (omp's other profile) is not this install's.
func TestGatewayStatusFileBoundToDir(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp")
	f.write(f.statusFile("omp", ".omp/agent/extensions/hepos-gateway-hep-qa"),
		`{"version":1,"signed_in":true,"subject":"old-profile","updated_at":"t"}`)

	f.env = config.Source{"OMP_PROFILE": "work"}
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp")

	if text := f.mustRun("", "gateway", "status"); strings.Contains(text, "old-profile") ||
		!strings.Contains(text, "not signed in") {
		t.Fatalf("status of the moved omp:\n%s", text)
	}
}
