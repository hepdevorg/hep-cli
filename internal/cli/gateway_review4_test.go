package cli_test

import (
	"os"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Review round 4 of PR #29, and hep-cli#34.

// openCodeOneAccount is `opencode auth list --format json` with one account.
const openCodeOneAccount = `[{"id":"hep-qa-infra","connections":[{"type":"credential","id":"cred_1"}]}]`

// TestGatewayOpenCodeRelativeDatabase: a relative OPENCODE_DB is where
// OpenCode 2.1.3 puts it, under $XDG_DATA_HOME/opencode.
func TestGatewayOpenCodeRelativeDatabase(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"XDG_DATA_HOME": f.path("data-a"), "OPENCODE_DB": "rel/oc.db"}
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")

	f.openCodeAuth = openCodeOneAccount
	f.env = nil
	f.mustRun("", "uninstall", "gateway", "--yes", "--logout")

	if !f.ranMatching("OPENCODE_DB="+f.path("data-a/opencode/rel/oc.db")+" ", "auth list") {
		t.Fatalf("OpenCode's relative database was not resolved like OpenCode does: %q", *f.ran)
	}
}

// TestGatewayOpenCodeUnsetDatabase: an install without OPENCODE_DB signs
// out with it unset, whatever the environment says later.
func TestGatewayOpenCodeUnsetDatabase(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")

	f.openCodeAuth = openCodeOneAccount
	f.env = config.Source{"OPENCODE_DB": f.path("later.db")}
	f.mustRun("", "uninstall", "gateway", "--yes", "--logout")

	if !f.ranMatching("-u OPENCODE_DB ", "auth list") || f.ranMatching("later.db") {
		t.Fatalf("OpenCode's sign-out did not unset OPENCODE_DB: %q", *f.ran)
	}
}

// TestGatewayOpenCodeStoreTargetChange: re-installing OpenCode with
// another credential database is refused (the record keeps the one with
// the sign-ins) unless --force.
func TestGatewayOpenCodeStoreTargetChange(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"XDG_DATA_HOME": f.path("data-a")}
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")

	f.env = config.Source{"XDG_DATA_HOME": f.path("data-b")}

	_, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "opencode")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "XDG_DATA_HOME") {
		t.Fatalf("re-install with another OpenCode database = %d, %q", code, stderr)
	}

	f.editManifest(func(manifest *gateway.Manifest) {
		if got := manifest.Installs["gateway/qa/opencode"].StoreEnv["XDG_DATA_HOME"]; got != f.path("data-a") {
			t.Fatalf("the refused re-install changed the record to %q", got)
		}
	})

	f.mustRun("", "install", "gateway", "--yes", "--force", "--harness", "opencode")
	f.editManifest(func(manifest *gateway.Manifest) {
		if got := manifest.Installs["gateway/qa/opencode"].StoreEnv["XDG_DATA_HOME"]; got != f.path("data-b") {
			t.Fatalf("--force kept %q", got)
		}
	})
}

// TestGatewayStoreEnvAllowlist: a tampered manifest cannot pass anything
// but OpenCode's database location to the child (hep-cli#34).
func TestGatewayStoreEnvAllowlist(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")
	f.editManifest(func(manifest *gateway.Manifest) {
		env := manifest.Installs["gateway/qa/opencode"].StoreEnv
		env["NODE_OPTIONS"] = "--require /tmp/evil.js"
		env["XDG_DATA_HOME"] = "relative/data"
	})

	f.openCodeAuth = openCodeOneAccount
	f.mustRun("", "uninstall", "gateway", "--yes", "--logout")

	if f.ranMatching("NODE_OPTIONS") || f.ranMatching("XDG_DATA_HOME=relative") || !f.ranMatching("auth list") {
		t.Fatalf("a tampered store_env reached OpenCode: %q", *f.ran)
	}
}

// Review round 5 of PR #29.

// TestGatewayOpenCodeTargetThroughSymlink: the database check knows the
// plugin directory through a symlinked configuration directory too.
func TestGatewayOpenCodeTargetThroughSymlink(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"OPENCODE_CONFIG_DIR": f.path("oc"), "XDG_DATA_HOME": f.path("data-a")}
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")

	if err := os.Symlink(f.path("oc"), f.path("oc-link")); err != nil {
		t.Fatal(err)
	}

	f.env = config.Source{"OPENCODE_CONFIG_DIR": f.path("oc-link"), "XDG_DATA_HOME": f.path("data-b")}

	if _, stderr, code := f.run("", "install", "gateway", "--yes", "--harness", "opencode"); code != int(exit.Blocked) {
		t.Fatalf("re-install through a symlink with another database = %d, %q", code, stderr)
	}
}

// TestGatewayOpenCodeSameDatabaseOtherDataHome: with the same absolute
// OPENCODE_DB, another XDG_DATA_HOME is the same database: no refusal.
func TestGatewayOpenCodeSameDatabaseOtherDataHome(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"OPENCODE_DB": f.path("oc.db"), "XDG_DATA_HOME": f.path("data-a")}
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")

	f.env = config.Source{"OPENCODE_DB": f.path("oc.db"), "XDG_DATA_HOME": f.path("data-b")}
	f.mustRun("", "install", "gateway", "--yes", "--harness", "opencode")
}
