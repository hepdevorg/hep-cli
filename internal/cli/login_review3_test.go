package cli_test

import (
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestSharedLoginWithExplicitQAOrigins(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.env = config.Source{
		"HEP_ISSUER_URL":            f.gateway.URL,
		"HEP_GATEWAY_URL":           f.gateway.URL,
		"HEP_TODO_API_URL":          "https://api.todo.qa.hepinfra.dev",
		"HEP_APPROVALS_API_URL":     "https://api.approvals.qa.hepinfra.dev",
		"HEP_APPROVALS_CONSOLE_URL": "https://app.approvals.qa.hepinfra.dev",
		"HEP_ACCOUNTS_API_URL":      "https://api.accounts.qa.hepinfra.dev",
	}
	f.login()

	f.env = config.Source{"HOME": f.path("second"), "XDG_CONFIG_HOME": f.path("other")}
	args := []string{"gateway", "token", "--realm=qa.hepinfra.dev", "--harness", "claude-code", "--auth", "login"}
	first := f.mustRun("", args...)

	f.env = config.Source{"HEP_ISSUER_URL": f.gateway.URL}
	if got := f.mustRun("", args...); got != first || !f.issuer.validAccess("Bearer "+got, gatewayAudience) {
		t.Fatal("the helper did not reuse the original QA token")
	}

	f.mustRun("", "logout")

	f.env = nil
	if out, _, code := f.run("", args...); code != int(exit.Auth) || out != "" || !f.issuer.ended.Load() {
		t.Fatal("logout did not reach the other terminal")
	}
}

func TestSharedFileLoginSurvivesRefreshWithKeyring(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()
	f.shift(14 * time.Minute)

	f.keyringDown = false
	args := []string{"gateway", "token", "--realm=qa.hepinfra.dev", "--harness", "claude-code", "--auth", "login"}
	refreshed := f.mustRun("", args...)

	f.keyringDown = true
	f.env = config.Source{"HOME": f.path("third"), "XDG_CONFIG_HOME": f.path("different")}

	if got := f.mustRun("", args...); got != refreshed || f.issuer.refreshes.Load() != 1 {
		t.Fatal("the file-only terminal lost the refreshed token")
	}

	f.shift(28 * time.Minute)

	if next := f.mustRun("", args...); next == refreshed || !f.issuer.validAccess("Bearer "+next, gatewayAudience) {
		t.Fatal("the file-only terminal could not rotate the successor")
	}
}

func TestFileLoginReplacementStaysVisibleWithoutKeyring(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()
	f.keyringDown = false
	f.login("--replace")

	f.keyringDown = true

	token := f.mustRun("", "gateway", "token", "--realm=qa.hepinfra.dev",
		"--harness", "claude-code", "--auth", "login")
	if !f.issuer.validAccess("Bearer "+token, gatewayAudience) || f.issuer.revokes.Load() != 1 {
		t.Fatal("the other terminal lost the replacement session")
	}
}

func TestFileSignInAndPendingRevokesAreSharedAcrossConfigHomes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()

	first := f.issuer.refreshToken()
	f.issuer.revokeStatus.Store(503)
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("other-config"), "HOME": f.path("other-home")}
	f.login("--replace")

	second := f.issuer.refreshToken()
	f.issuer.revokeStatus.Store(0)
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("third-config")}
	before := len(listOf(&f.issuer.revoked))
	f.mustRun("", "logout")

	if got := listOf(&f.issuer.revoked)[before:]; !slices.Equal(got, []string{second, first}) {
		t.Fatalf("logout in a third config root did not revoke both file-backed grants: %d revocations", len(got))
	}

	if f.exists(".local/state/hep/session/credentials/session-qa.hepinfra.dev.secret") ||
		f.exists(".local/state/hep/session/credentials/session-qa.hepinfra.dev-revoke.secret") {
		t.Fatal("logout left file-backed credentials behind")
	}
}

func TestRetireOnlyLegacyFilesInCurrentConfig(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()

	previous := f.issuer.refreshToken()
	f.issuer.revokeStatus.Store(503)
	f.login("--replace")

	current := f.issuer.refreshToken()

	const (
		shared = ".local/state/hep/session/credentials/"
		legacy = ".config/hep/credentials/"
		other  = "other-config/hep/credentials/"
	)

	files := []string{"session-qa.hepinfra.dev.secret", "session-qa.hepinfra.dev-revoke.secret"}
	for _, name := range files {
		body := f.read(shared + name)
		f.write(legacy+name, body)
		f.write(other+name, body)

		if err := os.Remove(f.path(shared + name)); err != nil {
			t.Fatal(err)
		}
	}

	devices := f.issuer.deviceForm.Load()
	if _, _, code := f.run("", "login"); code == 0 || f.issuer.deviceForm.Load() != devices {
		t.Fatal("login started a new approval while legacy revocation was unavailable")
	}

	for _, name := range files {
		if !f.exists(legacy + name) {
			t.Fatal("unconfirmed revocation lost an old credential")
		}
	}

	f.issuer.revokeStatus.Store(0)
	before := len(listOf(&f.issuer.revoked))
	f.mustRun("", "logout")

	if got := listOf(&f.issuer.revoked)[before:]; !slices.Equal(got, []string{current, previous}) {
		t.Fatalf("logout did not revoke both old grants: %d attempts", len(got))
	}

	for _, name := range files {
		if f.exists(legacy+name) || !f.exists(other+name) {
			t.Fatal("logout did not retire only the current config root's legacy files")
		}
	}
}

func TestLegacySignInTombstoneKeepsOlderKeyringGrantHidden(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	const marker = "old-config/hep/credentials/session-qa.hepinfra.dev.deleted"

	account, older := f.session(), f.issuer.refreshToken()
	approval := f.issuer.deviceForm.Load()
	f.write(marker, "")
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("old-config")}

	for _, shift := range []time.Duration{0, 14 * time.Minute} {
		f.shift(shift)

		out, stderr, code := f.run(
			"",
			"gateway",
			"token",
			"--realm=qa.hepinfra.dev",
			"--harness",
			"claude-code",
			"--auth",
			"login",
		)
		if code != int(exit.Blocked) || out != "" || !strings.Contains(stderr, "hep logout --env qa") {
			t.Errorf("token with an older sign-in deletion marker = exit %d, want blocked", code)
		}
	}

	if f.session() != account || f.issuer.refreshes.Load() != 0 || f.issuer.revokes.Load() != 0 {
		t.Fatal("ordinary token use reached or changed the hidden grant")
	}

	f.keyringDown = true
	if _, _, code := f.run("", "logout"); code == 0 || !f.exists(marker) {
		t.Fatal("logout discarded the marker without checking the hidden grant")
	}

	f.keyringDown = false
	f.issuer.revokeStatus.Store(503)

	if _, _, code := f.run("", "login"); code == 0 || !f.exists(marker) ||
		f.issuer.deviceForm.Load() != approval || f.session() != account {
		t.Fatal("login replaced the hidden grant before Accounts confirmed revocation")
	}

	f.issuer.revokeStatus.Store(0)
	f.deleteFails = true

	if _, _, code := f.run("", "logout"); code == 0 || !f.exists(marker) || f.session() != account {
		t.Fatal("logout discarded the marker before the keyring confirmed deletion")
	}

	f.deleteFails = false

	before := len(listOf(&f.issuer.revoked))
	f.mustRun("", "logout")

	if got := listOf(&f.issuer.revoked)[before:]; !slices.Equal(got, []string{older}) ||
		f.exists(marker) || f.session() != "" {
		t.Fatal("logout did not revoke the hidden grant and then clear its marker")
	}
}

func TestLoginRetiresTombstonedKeyringGrantBehindSharedFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	const (
		marker = ".config/hep/credentials/session-qa.hepinfra.dev.deleted"
		file   = ".local/state/hep/session/credentials/session-qa.hepinfra.dev.secret"
		prior  = "fixture-shared-file-refresh"
	)

	older := f.issuer.refreshToken()
	f.write(file, `{"version":1,"id":"shared-file","client_id":"hep","workspace":"ws_file",`+
		`"refresh_token":"`+prior+`","issuer":"`+f.gateway.URL+`"}`)
	f.write(marker, "")

	f.login("--replace")

	if got := listOf(&f.issuer.revoked); !slices.Equal(got, []string{older, prior}) ||
		f.exists(marker) || f.session() != "" || !strings.Contains(f.read(file), f.issuer.refreshToken()) {
		t.Fatal("login did not retire both previous grants before leaving the new sign-in")
	}
}

func TestOrdinaryTokenCommandBlocksWhenLegacyStoreCannotBeChecked(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.shift(14 * time.Minute)

	// An untraversable credential path must not be treated as absence.
	f.write("unavailable-config/hep/credentials", "not a directory")
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("unavailable-config")}

	_, stderr, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hepinfra.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	if code != int(exit.Blocked) || !strings.Contains(stderr, "hep login --env qa") ||
		f.issuer.refreshes.Load() != 0 || f.issuer.revokes.Load() != 0 {
		t.Fatalf("token with an inaccessible legacy store = %d, %q", code, stderr)
	}
}

func TestFileSignInThroughAliasOfSharedStore(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()

	alias := t.TempDir()
	if err := os.Symlink(f.path(".local/state/hep/session"), alias+"/hep"); err != nil {
		t.Fatal(err)
	}

	f.env = config.Source{"XDG_CONFIG_HOME": alias}
	f.mustRun("", "gateway", "token", "--realm=qa.hepinfra.dev", "--harness", "claude-code", "--auth", "login")

	previous := f.issuer.refreshToken()
	f.login("--replace")

	if got := listOf(&f.issuer.revoked); !slices.Equal(got, []string{previous}) {
		t.Fatalf("login through the alias did not replace the shared sign-in exactly once: %d attempts", len(got))
	}
}

func TestScopedKeyMarkerStaysWithItsConfigRoot(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(scopedKey("k"), "key", "store", "todo", "--key-stdin")
	f.keyringDown = true

	if _, _, code := f.run("", "key", "remove", "todo"); code != int(exit.Blocked) {
		t.Fatalf("the keyring marker did not protect the key in its config root: exit %d", code)
	}

	f.env = config.Source{"XDG_CONFIG_HOME": f.path("other-config")}

	if out := f.mustRun("", "key", "remove", "todo"); !strings.Contains(out, "No stored") {
		t.Fatal("another config root treated the original keyring marker as its own")
	}
}

func TestLoginAcrossConfigHomesKeepsLockedKeyringSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	previous := f.session()
	devices := f.issuer.deviceForm.Load()
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("other-config"), "HOME": f.path("other-home")}
	f.keyringDown = true

	_, stderr, code := f.run("", "login")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices || f.session() != previous ||
		f.exists(".local/state/hep/session/credentials/session-qa.hepinfra.dev.secret") {
		t.Fatalf("login over a locked keyring sign-in in another config root = %d, %q", code, stderr)
	}
}

func TestLoginKeepsLockedKeyringSignInFromOlderHep(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	if err := os.Remove(f.path(".local/state/hep/session/credentials/session-qa.hepinfra.dev.keyring")); err != nil {
		t.Fatal(err)
	}

	f.write(".config/hep/credentials/session-qa.hepinfra.dev.keyring", "")
	f.keyringDown = true
	devices := f.issuer.deviceForm.Load()

	_, stderr, code := f.run("", "login")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices {
		t.Fatalf("login over a locked sign-in created by older hep = %d, %q", code, stderr)
	}

	f.keyringDown = false
	f.mustRun("", "logout")

	if f.exists(".config/hep/credentials/session-qa.hepinfra.dev.keyring") {
		t.Fatal("logout left the old keyring marker after confirming the sign-in was removed")
	}
}

// TestRevokeListOutlivesTheSessionMarker: a locked keychain may hold earlier grants
// after the active sign-in is gone. Their marker protects the list from a file
// sign-in in another config root until the keychain can be read again.
func TestRevokeListOutlivesTheSessionMarker(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	replaced := replaceTwice(f)

	// The issuer ends the active sign-in: it is deleted, the list stays in the keychain.
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")
	f.issuer.ended.Store(true)
	f.shift(14 * time.Minute)

	if _, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hepinfra.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code !=
		int(exit.Auth) ||
		f.session() != "" {
		t.Fatalf("token after the issuer ended the sign-in = %d", code)
	}

	// A first file sign-in can be kept without replacing any prior grant.
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("other-config")}
	f.keyringDown = true
	f.issuer.revokeStatus.Store(0)
	f.login()

	if !f.exists(".local/state/hep/session/credentials/session-qa.hepinfra.dev.secret") ||
		f.exists("other-config/hep/credentials/session-qa.hepinfra.dev.secret") {
		t.Fatal("the opted-in file did not stay in the account's shared store")
	}

	devices := f.issuer.deviceForm.Load()

	_, stderr, code := f.run("", "login", "--replace")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices {
		t.Fatalf("a second file sign-in over a locked keychain list = %d, %q", code, stderr)
	}

	// The keychain answers again: logout revokes the list it still holds.
	f.keyringDown = false

	before := len(listOf(&f.issuer.revoked))

	if _, stderr, code = f.run("", "logout"); code != 0 {
		t.Fatalf("logout = %d, %q", code, stderr)
	}

	revoked := listOf(&f.issuer.revoked)[before:]
	for _, token := range replaced {
		if !slices.Contains(revoked, token) {
			t.Fatalf("the keychain's %s was never revoked: %q", token, revoked)
		}
	}
}

// TestPendingRevokeGoesOnlyToItsIssuer: a replaced sign-in of another issuer is never sent
// to this one (which would answer 200 for a token it does not know); it stays recorded.
func TestPendingRevokeGoesOnlyToItsIssuer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	previous := f.issuer.refreshToken()

	f.issuer.revokeStatus.Store(503)
	f.login("--replace")

	// The environment's issuer changed since that sign-in was replaced.
	name := credentials.Service + "/session-qa.hepinfra.dev-revoke"
	f.ring.secrets[name] = strings.Replace(f.ring.secrets[name], `"issuer":"`+f.gateway.URL,
		`"issuer":"https://other.example`, 1)

	f.issuer.revokeStatus.Store(0)

	before := len(listOf(&f.issuer.revoked))

	f.login("--replace")

	if revoked := listOf(&f.issuer.revoked)[before:]; slices.Contains(revoked, previous) ||
		!strings.Contains(f.pendingRevoke(), `"`+previous+`"`) {
		t.Fatalf("another issuer's sign-in was sent here (%q) or dropped", revoked)
	}
}

// TestUninstallLogoutLeavesPendingRevokes: uninstall --logout that revoked hep's sign-in
// but not earlier, replaced ones reports it signed out, and that hep keeps the rest.
func TestUninstallLogoutLeavesPendingRevokes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	replaceTwice(f)
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	var calls atomic.Int64

	status := func() int64 {
		if calls.Add(1) > 1 {
			return 503
		}

		return 0
	}
	f.issuer.revokeStatusOf.Store(&status)

	stdout, stderr, code := f.run("", "uninstall", "gateway", "--yes", "--logout")
	if code != 0 || f.session() != "" || !strings.Contains(stdout, "Signed hep out") ||
		!strings.Contains(stdout, "tries again") {
		t.Fatalf("uninstall --logout leaving replaced sign-ins = %d, %q, %q", code, stdout, stderr)
	}

	if !strings.Contains(f.pendingRevoke(), `"entries"`) {
		t.Fatal("the replaced sign-ins the issuer did not revoke were dropped")
	}
}

// A keyring-less user's old deletion marker hides nothing hep put in a
// keyring, so login and logout retire it instead of failing closed forever.
func TestLegacyTombstoneWithoutKeyringDoesNotLockOutFileStorage(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true

	const marker = "old-config/hep/credentials/session-qa.hepinfra.dev.deleted"

	f.write(marker, "")
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("old-config")}

	f.login()

	if f.exists(marker) {
		t.Fatal("login kept a marker that hides no keyring entry")
	}

	f.write(marker, "")
	f.mustRun("", "logout")

	if f.exists(marker) {
		t.Fatal("logout kept a marker that hides no keyring entry")
	}
}
