package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Review round 2 of PR #29, and hep-cli#32.

// TestGatewayLegacyProfileKeepsUserSettings: migrating hep's old
// whole-file Codex profile removes only the keys hep wrote, while they
// still hold hep's values; the person's own settings stay.
func TestGatewayLegacyProfileKeepsUserSettings(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "codex")

	profile := ".codex/hep-qa.config.toml"
	legacy := "# Written by `hep gateway install`; `codex --profile hep-qa` selects hepos Gateway (QA).\n" +
		"model_provider = \"hep-qa\"\nmodel = \"claude-opus-5.5\"\nmodel_catalog_json = \"" +
		f.path(".codex/hep-qa.models.json") + "\"\nweb_search = \"disabled\"\n"
	f.write(profile, legacy+"approval_policy = \"never\"\n\n[tui]\nscreen_reader_detection_done = true\n")

	f.editManifest(func(manifest *gateway.Manifest) {
		record := manifest.Installs["qa/codex"].Files[f.path(profile)]
		record.Values = []gateway.ValueRecord{{Kind: gateway.KindFile, Hash: sha(legacy)}}
		record.Written = sha(legacy)
	})

	f.mustRun("", "gateway", "install", "--yes", "--harness", "codex")

	got := f.read(profile)
	if !strings.Contains(got, `approval_policy = "never"`) || !strings.Contains(got, "[tui]") ||
		strings.Contains(got, "# Written") || strings.Contains(got, "model_catalog_json") {
		t.Fatalf("the migrated profile:\n%s", got)
	}

	f.mustRun("", "gateway", "uninstall", "--yes")

	if got = f.read(profile); !strings.Contains(got, `approval_policy = "never"`) || !strings.Contains(got, "[tui]") {
		t.Fatalf("uninstall lost the person's settings:\n%s", got)
	}
}

// TestGatewayCodexEffectiveCatalog: the catalog check sees the planned
// result: a custom model_catalog_json that switching from key mode would
// restore, or one in the profile file, is refused before anything is
// written.
func TestGatewayCodexEffectiveCatalog(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".codex/config.toml", "model_catalog_json = \"/opt/custom.json\"\n")
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--make-default",
		"--harness", "codex")

	keyed := f.read(".codex/config.toml")

	_, stderr, code := f.run("", "gateway", "install", "--yes", "--make-default", "--harness", "codex")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "model_catalog_json") ||
		f.read(".codex/config.toml") != keyed {
		t.Fatalf("login mode that would restore a custom catalog = %d, %q", code, stderr)
	}

	g := newFixture(t)
	g.mustRun("", "gateway", "install", "--yes", "--harness", "codex")
	g.write(".codex/hep-qa.config.toml", g.read(".codex/hep-qa.config.toml")+"model_catalog_json = \"/opt/x.json\"\n")

	if _, stderr, code = g.run("", "gateway", "install", "--yes", "--harness", "codex"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "model_catalog_json") {
		t.Fatalf("login mode with a catalog in the profile = %d, %q", code, stderr)
	}
}

// TestGatewayFreshTokenOtherIssuer: a still-fresh access token of another
// issuer's sign-in is not handed out either, nor used by status.
func TestGatewayFreshTokenOtherIssuer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")

	name := credentials.Service + "/gateway-qa-session"
	f.ring.secrets[name] = strings.Replace(f.ring.secrets[name], `"issuer":"`+f.gateway.URL,
		`"issuer":"https://other.example`, 1)

	stdout, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != int(exit.Auth) || stdout != "" {
		t.Fatalf("a fresh token of another issuer = %d, %q", code, stdout)
	}

	if text := f.mustRun("", "gateway", "status"); !strings.Contains(text, "another issuer") ||
		strings.Contains(text, "3 models") {
		t.Fatalf("status used another issuer's sign-in:\n%s", text)
	}
}

// TestGatewayPiRevokeFailureKeepsPi: when the issuer does not confirm Pi's
// sign-out, Pi stays installed (the rest is removed), so the same command
// can retry; it then signs Pi out and removes it.
func TestGatewayPiRevokeFailureKeepsPi(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp,pi")
	f.write(".pi/agent/auth.json", `{"hep-qa":{"type":"oauth","refresh":"rt-pi"}}`)
	f.issuer.revokeStatus.Store(503)

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--yes", "--logout")
	if code == 0 || !f.exists(".pi/agent/extensions/hepos-gateway-hep-qa/index.ts") ||
		f.exists(".omp/agent/extensions") || f.ranMatching("auth logout hep-qa") {
		t.Fatalf("uninstall --logout with Pi's revoke failing = %d, %q, %q", code, stdout, stderr)
	}

	if !strings.Contains(stdout+stderr, "uninstall --logout --harness pi") {
		t.Fatalf("no way to retry:\n%s%s", stdout, stderr)
	}

	f.issuer.revokeStatus.Store(0)
	f.mustRun("", "gateway", "uninstall", "--yes", "--logout", "--harness", "pi")

	if f.exists(".pi/agent/extensions") || !f.ranMatching("auth logout hep-qa") ||
		f.issuer.revokeForm.Load().Get("token") != "rt-pi" {
		t.Fatalf("the retry did not sign Pi out: %q", *f.ran)
	}
}

// TestGatewayPiLogoutWithoutRecordedDir: a Pi install record without its
// extension directory (a damaged manifest) is not signed out in a guessed
// directory; hep says what to run.
func TestGatewayPiLogoutWithoutRecordedDir(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "gateway", "install", "--yes", "--harness", "pi")
	f.editManifest(func(manifest *gateway.Manifest) {
		for path := range manifest.Installs["qa/pi"].Files {
			if strings.HasSuffix(path, "/index.ts") {
				delete(manifest.Installs["qa/pi"].Files, path)
			}
		}
	})

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--yes", "--logout")
	if code != 0 || f.ranMatching("auth logout") || !strings.Contains(stdout, "pi auth logout hep-qa") {
		t.Fatalf("uninstall --logout without Pi's directory = %d, %q, %q, ran %q", code, stdout, stderr, *f.ran)
	}
}

// TestGatewayOpenCodeLogoutInstalledRoot: OpenCode signs out with the
// configuration directory it was installed in, and every stored account of
// the integration goes; others stay.
func TestGatewayOpenCodeLogoutInstalledRoot(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"OPENCODE_CONFIG_DIR": f.path("oc-a")}
	f.mustRun("", "gateway", "install", "--yes", "--harness", "opencode")

	f.openCodeAuth = `[{"id":"hep-qa","name":"hepos Gateway (QA)","connections":[` +
		`{"type":"credential","id":"cred_2","label":"hepos Gateway (QA) 2","method":"oauth"},` +
		`{"type":"credential","id":"cred_1","label":"hepos Gateway (QA)","method":"oauth"}]},` +
		`{"id":"other","name":"Other","connections":[{"type":"credential","id":"cred_x","label":"Other"}]}]`
	f.env = config.Source{"OPENCODE_CONFIG_DIR": f.path("oc-b")}

	stdout := f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	root := "OPENCODE_CONFIG_DIR=" + f.path("oc-a") + " "
	if !f.ranMatching(root, "auth list --standalone --format json") ||
		!f.ranMatching(root, "auth logout --standalone hep-qa cred_1") ||
		!f.ranMatching(root, "auth logout --standalone hep-qa cred_2") || f.ranMatching("cred_x") {
		t.Fatalf("OpenCode sign-out ran %q\n%s", *f.ran, stdout)
	}
}

// TestGatewayKeyDeletedOnlyWhenDeleted: --json says key_deleted only when
// the key is gone (here the OS credential store refuses the deletion; no
// file permissions involved, so it holds for root too).
func TestGatewayKeyDeletedOnlyWhenDeleted(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")
	f.deleteFails = true

	stdout, _, code := f.run("", "gateway", "uninstall", "--yes", "--logout", "--json")

	var report struct {
		Logout struct {
			KeyDeleted bool `json:"key_deleted"`
		} `json:"logout"`
	}

	if code == 0 || sonic.Unmarshal([]byte(stdout), &report) != nil || report.Logout.KeyDeleted ||
		f.storedKey() != testKey {
		t.Fatalf("a failed key deletion = %d, %q", code, stdout)
	}
}

// Review round 3 of PR #29, and hep-cli#33.

// TestGatewayLegacyProfileKeepsModel: the migration never removes `model`,
// whether the person changed it (Codex /model) or it is still hep's.
func TestGatewayLegacyProfileKeepsModel(t *testing.T) {
	t.Parallel()

	for _, model := range []string{"claude-opus-5.5", "gpt-from-slash-model"} {
		f := newFixture(t)
		f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "codex")

		profile := ".codex/hep-qa.config.toml"
		legacy := "# Written by `hep gateway install`; `codex --profile hep-qa` selects hepos Gateway (QA).\n" +
			"model_provider = \"hep-qa\"\nmodel = \"claude-opus-5.5\"\nweb_search = \"disabled\"\n"
		f.write(profile, strings.Replace(legacy, "claude-opus-5.5", model, 1)+"\n[tui]\nx = true\n")

		f.editManifest(func(manifest *gateway.Manifest) {
			record := manifest.Installs["qa/codex"].Files[f.path(profile)]
			record.Values = []gateway.ValueRecord{{Kind: gateway.KindFile, Hash: sha(legacy)}}
			record.Written = sha(legacy)
		})

		f.mustRun("", "gateway", "install", "--yes", "--harness", "codex")

		if got := f.read(profile); !strings.Contains(got, `model = "`+model+`"`) {
			t.Fatalf("the migration removed model %q:\n%s", model, got)
		}
	}
}

// TestGatewayOpenCodeLogoutInstalledDatabase: OpenCode's sign-out uses the
// credential database the install saw (OPENCODE_DB, XDG_DATA_HOME), not
// the environment's at uninstall.
func TestGatewayOpenCodeLogoutInstalledDatabase(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"XDG_DATA_HOME": f.path("data-a"), "OPENCODE_DB": f.path("data-a/oc.db")}
	f.mustRun("", "gateway", "install", "--yes", "--harness", "opencode")

	f.openCodeAuth = `[{"id":"hep-qa","connections":[{"type":"credential","id":"cred_1"}]}]`
	f.env = config.Source{"XDG_DATA_HOME": f.path("data-b"), "OPENCODE_DB": f.path("data-b/oc.db")}
	f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	for _, command := range []string{"auth list", "auth logout --standalone hep-qa cred_1"} {
		if !f.ranMatching("XDG_DATA_HOME="+f.path("data-a")+" ", "OPENCODE_DB="+f.path("data-a/oc.db")+" ",
			command) {
			t.Fatalf("OpenCode's %s ran against another database: %q", command, *f.ran)
		}
	}
}

// TestGatewayCodex166WithoutKeyring: Codex 0.166 without an OS keyring is
// refused up front, with or without --allow-file-storage.
func TestGatewayCodex166WithoutKeyring(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.166.0"
	f.keyringDown = true

	_, stderr, code := f.run("", "gateway", "install", "--yes", "--harness", "codex")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "0.167") || !strings.Contains(stderr, "--auth key") ||
		f.exists(".codex/config.toml") {
		t.Fatalf("Codex 0.166 without a keyring = %d, %q", code, stderr)
	}
}
