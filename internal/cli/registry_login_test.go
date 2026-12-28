package cli_test

import (
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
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

	stdout, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer", "--skill", "pdf",
		"--harness", "omp,claude-code")
	if code != 0 || strings.Contains(stderr, "key") {
		t.Fatalf("install registry = %d, %q, %q", code, stdout, stderr)
	}

	if f.ring.secrets[credentials.Service+"/registry-qa.hep.dev"] != "" {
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
				SignedIn bool `json:"signed_in"`
			} `json:"sign_in"`
			Auth string `json:"auth"`
			Key  string `json:"key"`
		} `json:"registry"`
	}

	stdout = f.mustRun("", "status", "--json")
	if sonic.Unmarshal([]byte(stdout), &status) != nil || status.Registry.Auth != "login" ||
		!status.Registry.SignIn.SignedIn || strings.Contains(stdout, `"granted"`) || status.Registry.Key != "missing" {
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

	_, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer", "--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hepos Registry is unavailable") ||
		!strings.Contains(stderr, "hep workspaces use") || strings.Contains(stderr, "--replace") ||
		fake.requests.Load() != 0 || f.exists("tools.log") {
		t.Fatalf("install registry without the Registry = %d, %q", code, stderr)
	}
}

// TestRegistryLoginNeedsASignIn: without a sign-in and a terminal to make
// one, the install says how and sends nothing.
func TestRegistryLoginNeedsASignIn(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)

	_, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer", "--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "run `hep login --env qa`") ||
		fake.requests.Load() != 0 || f.exists("tools.log") {
		t.Fatalf("install registry signed out = %d, %q", code, stderr)
	}
}

// TestRegistryUninstallLogout: uninstall --logout signs hep out once nothing uses
// its sign-in, and deletes the Registry's key, refused while a tool left still
// uses it.
func TestRegistryUninstallLogout(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.login()
	f.mustAdd("", "--yes", "--agent", "reviewer", "--harness", "omp")

	stdout := f.mustRun("", "uninstall", "--yes", "--logout")
	if f.session() != "" || f.issuer.revokes.Load() != 1 || !strings.Contains(stdout, "Signed hep out") {
		t.Fatalf("--logout = %q", stdout)
	}

	// Key mode: the key goes with the last harness using it.
	if _, stderr, code := f.addArtifacts(testKey, "--auth", "key", "--key-stdin", "--yes", "--agent",
		"reviewer", "--harness", "omp,claude-code"); code != 0 {
		t.Fatalf("install registry --auth key = %d, %q", code, stderr)
	}

	_, stderr, code := f.run("", "uninstall", "--yes", "--harness", "omp", "--logout")
	if code != int(exit.Usage) ||
		!strings.Contains(stderr, "--logout deletes the workspace key that Claude Code still uses; uninstall it too") ||
		f.ring.secrets[credentials.Service+"/registry-qa.hep.dev"] != testKey {
		t.Fatalf("a partial --logout = %d, %q", code, stderr)
	}

	f.mustRun("", "uninstall", "--yes", "--logout")

	if f.ring.secrets[credentials.Service+"/registry-qa.hep.dev"] != "" {
		t.Fatal("the key-mode --logout kept the key")
	}
}

// tokenNumber is which access token of the fixture's issuer auth carries
// (its ".sig<n>" suffix), 0 for none.
func tokenNumber(auth string) int64 {
	_, n, ok := strings.Cut(auth, ".sig")
	if !ok {
		return 0
	}

	number, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return 0
	}

	return number
}

// TestRegistryInstallStaysOnItsSignIn: once another `hep login` (perhaps to
// another workspace) replaces the sign-in an install began on, nothing more
// goes to the Registry under the new one: the install stops before any tool
// runs and says to run it again.
func TestRegistryInstallStaysOnItsSignIn(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	// Private files stand in for the OS credential store: two hep processes use it at once.
	f.keyringDown = true
	f.login()

	var before atomic.Int64

	relogin := func() {
		before.Store(f.issuer.issued.Load())
		f.login("--replace")
	}
	fake.onRequest.Store(&relogin)

	_, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "sign-in changed during the install") ||
		f.exists("tools.log") {
		t.Fatalf("install across a new sign-in = %d, %q", code, stderr)
	}

	for _, auth := range listOf(&fake.seen) {
		if tokenNumber(auth) > before.Load() {
			t.Fatal("a Registry request carried the new sign-in's token")
		}
	}
}

func TestRegistryInstallStopsOnWorkspaceSwitch(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	newFakeAccounts(t, f)
	f.keyringDown = true
	f.login()

	var switched atomic.Bool

	switchWorkspace := func() {
		switched.Store(true)

		if _, stderr, code := f.run("", "workspaces", "use", "Delta"); code != 0 {
			t.Errorf("switch failed: %s", stderr)
		}
	}
	fake.onRequest.Store(&switchWorkspace)

	_, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer", "--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "sign-in changed during the install") ||
		f.exists("tools.log") || !switched.Load() || f.issuer.redemptions.Load() != 1 || f.issuer.revokes.Load() != 0 {
		t.Fatalf("install crossed workspaces: %d %s", code, stderr)
	}

	for _, auth := range listOf(&fake.seen) {
		if claims, ok := claimsOf(strings.TrimPrefix(auth, "Bearer ")); !ok || claims.Workspace != acmeWorkspace {
			t.Fatal("a hepos Registry request used the new workspace")
		}
	}
}

// TestRegistryInstallKeepsItsOwnSignIn: an install that signs in binds to
// that sign-in. When another `hep login` replaces it right after (before
// the install's first token), the install neither adopts nor refreshes the
// new one, and sends the Registry nothing.
func TestRegistryInstallKeepsItsOwnSignIn(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.terminal = true

	var (
		phase     atomic.Int32
		refreshes atomic.Int64
	)

	// The install's own sign-in asked for the Registry's audience; the next
	// read of the stored sign-in, outside its lock, is the install's first
	// mint: another hep signs in just before it.
	f.onRingGet = func(user string) {
		if user != "session-qa.hep.dev" || !slices.Contains(listOf(&f.issuer.resources), registryAudience) ||
			!phase.CompareAndSwap(0, 1) {
			return
		}

		f.login("--replace")
		refreshes.Store(f.issuer.refreshes.Load())
	}

	_, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer", "--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "sign-in changed during the install") ||
		phase.Load() != 1 || fake.requests.Load() != 0 || f.exists("tools.log") ||
		f.issuer.refreshes.Load() != refreshes.Load() {
		t.Fatalf("install whose sign-in was replaced = %d, %q (Registry requests %d)", code, stderr,
			fake.requests.Load())
	}
}

// TestRegistryFirstSignInToAFile: in a terminal without an OS credential
// store, the install's own sign-in goes to a private file.
func TestRegistryFirstSignInToAFile(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.keyringDown = true
	f.terminal = true

	_, stderr, code := f.addArtifacts("", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "To sign hep in") || f.issuer.redemptions.Load() != 1 {
		t.Fatalf("install signing in to a file = %d, %q", code, stderr)
	}

	for _, auth := range listOf(&fake.seen) {
		if !f.issuer.validAccess(auth, registryAudience) {
			t.Fatal("a Registry request without a heps-api token")
		}
	}
}

// TestRegistryDryRunMintsItsToken: a dry run gets an access token from hep's
// sign-in as the list does, and changes nothing else; it signs nobody in.
func TestRegistryDryRunMintsItsToken(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.terminal = true

	args := []string{"--dry-run", "--agent", "reviewer", "--harness", "omp"}

	if _, stderr, code := f.addArtifacts("", args...); code != int(exit.Auth) || f.session() != "" ||
		f.issuer.deviceForm.Load() != nil || fake.requests.Load() != 0 {
		t.Fatalf("dry run signed out = %d, %q", code, stderr)
	}

	f.terminal = false
	f.login()

	before := f.snapshot()

	for range 2 {
		stdout, stderr, code := f.addArtifacts("", args...)
		if code != 0 || !strings.Contains(stdout, "agnthub add ") || f.cachedToken("registry") == "" {
			t.Fatalf("dry run = %d, %q, %q", code, stdout, stderr)
		}

		// The next one needs a new token.
		f.shift(15 * time.Minute)
	}

	if runs := f.toolRuns(); len(runs) != 0 {
		t.Errorf("a dry run ran %q", runs)
	}

	// The fake agnthub's own logs of being asked for its plan.
	after := f.snapshot()
	delete(after, "tools.log")
	delete(after, "tools.env")
	assertSame(t, before, after, "a dry run")
}

func TestOrdinaryCommandsBlockOnLegacyWorkspace(t *testing.T) {
	t.Parallel()

	f, fake := newRegistryFixture(t)
	f.login()
	f.mustRun("", "skills", "list")

	const path = "old-config/hep/credentials/session-qa.hep.dev.secret"

	body := `{"version":1,"id":"legacy-sign-in","client_id":"hep","workspace":"ws_legacy",` +
		`"refresh_token":"fixture-legacy-refresh","issuer":"` + f.gateway.URL + `"}`
	f.write(path, body)
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("old-config")}

	account, token := f.session(), f.cachedToken("registry")
	refreshes, revokes := f.issuer.refreshes.Load(), f.issuer.revokes.Load()
	requests, approval := fake.requests.Load(), f.issuer.deviceForm.Load()

	mint := []string{"gateway", "token", "--realm=qa.hep.dev", "--harness", "claude-code", "--auth", "login"}
	cached := []string{"skills", "add", "--subagent", "reviewer", "--dry-run", "--harness", "omp"}

	for _, args := range [][]string{mint, cached, mint} {
		out, stderr, code := f.run("", args...)
		if code != int(exit.Blocked) || out != "" || !strings.Contains(stderr, "hep login --env qa") ||
			!strings.Contains(stderr, "hep logout --env qa") {
			t.Errorf("%v: expected an explicit login or logout, got exit %d", args, code)
		}

		// Exercise both fast cached paths first, then force a token refresh.
		if args[0] == "skills" {
			f.shift(14 * time.Minute)
		}
	}

	if f.issuer.refreshes.Load() != refreshes || f.issuer.revokes.Load() != revokes ||
		fake.requests.Load() != requests || f.issuer.deviceForm.Load() != approval ||
		f.session() != account || f.cachedToken("registry") != token || f.read(path) != body {
		t.Fatal("ordinary commands used or changed the shared or legacy sign-in")
	}

	// With no shared sign-in, an interactive install must not start its
	// usual automatic sign-in and retire the legacy workspace as a side effect.
	delete(f.ring.secrets, credentials.Service+"/session-qa.hep.dev")
	f.terminal = true

	_, stderr, code := f.run("", "install", "--yes", "--harness", "claude-code")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "hep login --env qa") ||
		f.issuer.deviceForm.Load() != approval || f.issuer.revokes.Load() != revokes || f.read(path) != body {
		t.Fatalf("interactive install with only a legacy sign-in = %d, %q", code, stderr)
	}
}

// TestRegistryLogoutKeepsAKeyStillInUse: --logout keeps the key while a
// key-mode placement hep could not remove (changed since) is still
// recorded.
func TestRegistryLogoutKeepsAKeyStillInUse(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)

	if _, stderr, code := f.installRegistryKey(testKey, "--key-stdin", "--yes", "--agent", "reviewer", "--harness",
		"omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.write(".omp/agent/agents/reviewer.md", "mine\n")

	stdout, stderr, code := f.run("", "uninstall", "--yes", "--logout")
	if code != int(exit.Blocked) || f.ring.secrets[credentials.Service+"/registry-qa.hep.dev"] != testKey ||
		len(f.registryPackages()) == 0 {
		t.Fatalf("--logout with a kept placement = %d, %q, %q", code, stdout, stderr)
	}
}
