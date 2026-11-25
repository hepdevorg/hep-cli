package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// TestRegistryLoginMode: the Registry installs on hep's sign-in by default.
// The catalogue's requests and the tools' git carry heps-api tokens minted
// from it, never a key (none is asked for or stored); a token the Registry
// refuses is replaced by one not sent before; status shows the mode.
func TestRegistryLoginMode(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.login()
	fake.refuseOnce.Store(true)

	stdout, stderr, code := f.run("", "install", "registry", "--yes", "--agent", "reviewer", "--skill", "pdf",
		"--harness", "omp,claude-code")
	if code != 0 || strings.Contains(stderr, "key") {
		t.Fatalf("install registry = %d, %q, %q", code, stdout, stderr)
	}

	if f.ring.secrets[credentials.Service+"/registry-qa"] != "" {
		t.Fatal("login mode stored a Registry key")
	}

	seen := listOf(&fake.seen)
	if len(seen) < 2 || seen[0] == seen[1] {
		t.Fatalf("the refused token was sent again: %d requests", len(seen))
	}

	for _, auth := range seen {
		if !f.issuer.validAccess(auth, registryAudience) {
			t.Fatal("a Registry request without a heps-api token")
		}
	}

	header := "|http." + f.registryURL + "/git/.extraHeader=Authorization: "
	runs := strings.Split(strings.TrimSpace(f.read("tools.env")), "\n")

	for _, run := range runs {
		_, auth, ok := strings.Cut(run, header)
		if !ok || !f.issuer.validAccess(auth, registryAudience) {
			t.Fatalf("a tool's git has no heps-api token (%d runs)", len(runs))
		}
	}

	if output := stdout + stderr + f.read("tools.log"); strings.Contains(output, ".sig") ||
		strings.Contains(output, "rt-") {
		t.Fatal("a token on an argument or output")
	}

	var status struct {
		Registry struct {
			SignIn struct {
				Granted  *bool `json:"granted"`
				SignedIn bool  `json:"signed_in"`
			} `json:"sign_in"`
			Auth string `json:"auth"`
			Key  string `json:"key"`
		} `json:"registry"`
	}

	stdout = f.mustRun("", "status", "--json")
	if sonic.Unmarshal([]byte(stdout), &status) != nil || status.Registry.Auth != "login" ||
		!status.Registry.SignIn.SignedIn || status.Registry.SignIn.Granted == nil ||
		!*status.Registry.SignIn.Granted || status.Registry.Key != "missing" {
		t.Fatalf("status --json = %s", stdout)
	}

	if stdout = f.mustRun("", "status"); !strings.Contains(stdout, "hepos Registry (") ||
		!strings.Contains(stdout, "auth: login") || !strings.Contains(stdout, "hep's sign-in: "+issuerEmail) {
		t.Fatalf("status:\n%s", stdout)
	}
}

// TestRegistryNotGranted: a sign-in without the Registry stops its install
// before any request, with the way back.
func TestRegistryNotGranted(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.issuer.refuse(registryAudience)
	f.login()

	_, stderr, code := f.run("", "install", "registry", "--yes", "--agent", "reviewer", "--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hepos Registry is not part of hep's hepos sign-in") ||
		!strings.Contains(stderr, "run `hep login --env qa`") || fake.requests.Load() != 0 || f.exists("tools.log") {
		t.Fatalf("install registry without the Registry = %d, %q", code, stderr)
	}
}

// TestRegistryLoginNeedsASignIn: without a sign-in and a terminal to make
// one, the install says how and sends nothing.
func TestRegistryLoginNeedsASignIn(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	_, stderr, code := f.run("", "install", "registry", "--yes", "--agent", "reviewer", "--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "run `hep login --env qa`") ||
		fake.requests.Load() != 0 || f.exists("tools.log") {
		t.Fatalf("install registry signed out = %d, %q", code, stderr)
	}
}

// TestRegistryUninstallLogout: uninstall registry --logout deletes the
// Registry's key (refused while a harness left still uses it) and signs hep
// out once no install of any product uses its sign-in, as for hepm.
func TestRegistryUninstallLogout(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.login()
	f.mustRun("", "install", "registry", "--yes", "--agent", "reviewer", "--harness", "omp")
	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")

	stdout := f.mustRun("", "uninstall", "registry", "--yes", "--logout")
	if f.session() == "" || f.issuer.revokes.Load() != 0 ||
		!strings.Contains(stdout, "Kept hep's sign-in: omp (hepos MCP Gateway) still use it") {
		t.Fatalf("the Registry's --logout with hepm on hep's sign-in = %q", stdout)
	}

	f.mustRun("", "install", "registry", "--yes", "--agent", "reviewer", "--harness", "omp")

	stdout = f.mustRun("", "uninstall", "hepm", "--yes", "--logout")
	if f.session() == "" || !strings.Contains(stdout, "Kept hep's sign-in: agnthub (hepos Registry) still use it") {
		t.Fatalf("hepm's --logout with the Registry on hep's sign-in = %q", stdout)
	}

	stdout = f.mustRun("", "uninstall", "registry", "--yes", "--logout")
	if f.session() != "" || f.issuer.revokes.Load() != 1 || !strings.Contains(stdout, "Signed hep out") {
		t.Fatalf("the last --logout = %q", stdout)
	}

	// Key mode: the key goes with the last harness using it.
	if _, stderr, code := f.run(testKey, "install", "registry", "--auth", "key", "--key-stdin", "--yes", "--agent",
		"reviewer", "--harness", "omp,claude-code"); code != 0 {
		t.Fatalf("install registry --auth key = %d, %q", code, stderr)
	}

	_, stderr, code := f.run("", "uninstall", "registry", "--yes", "--harness", "omp", "--logout")
	if code != int(exit.Usage) || !strings.Contains(stderr, "--logout deletes the key Claude Code still use;") ||
		f.ring.secrets[credentials.Service+"/registry-qa"] != testKey {
		t.Fatalf("a partial --logout = %d, %q", code, stderr)
	}

	stdout = f.mustRun("", "uninstall", "registry", "--yes", "--logout")
	if f.ring.secrets[credentials.Service+"/registry-qa"] != "" ||
		!strings.Contains(stdout, "Deleted the stored hepos Registry key for --env qa") {
		t.Fatalf("the key-mode --logout = %q", stdout)
	}
}
