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

func TestLoginAcrossConfigHomesKeepsLockedKeyringSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	previous := f.session()
	devices := f.issuer.deviceForm.Load()
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("other-config"), "HOME": f.path("other-home")}
	f.keyringDown = true

	_, stderr, code := f.run("", "login", "--allow-file-storage")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices || f.session() != previous ||
		f.exists("other-config/hep/credentials/session-qa.secret") {
		t.Fatalf("login over a locked keyring sign-in in another config root = %d, %q", code, stderr)
	}
}

func TestLoginKeepsLockedKeyringSignInFromOlderHep(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	if err := os.Remove(f.path(".hep-session/credentials/session-qa.keyring")); err != nil {
		t.Fatal(err)
	}

	f.write(".config/hep/credentials/session-qa.keyring", "")
	f.keyringDown = true
	devices := f.issuer.deviceForm.Load()

	_, stderr, code := f.run("", "login", "--allow-file-storage")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices {
		t.Fatalf("login over a locked sign-in created by older hep = %d, %q", code, stderr)
	}

	f.keyringDown = false
	f.mustRun("", "logout")

	if f.exists(".config/hep/credentials/session-qa.keyring") {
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

	if _, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login"); code !=
		int(exit.Auth) || f.session() != "" {
		t.Fatalf("token after the issuer ended the sign-in = %d", code)
	}

	// A first file sign-in can be kept without replacing any prior grant.
	f.env = config.Source{"XDG_CONFIG_HOME": f.path("other-config")}
	f.keyringDown = true
	f.issuer.revokeStatus.Store(0)
	f.login("--allow-file-storage")

	if !f.exists("other-config/hep/credentials/session-qa.secret") ||
		f.exists(".config/hep/credentials/session-qa.secret") {
		t.Fatal("the opted-in file did not stay in the chosen config root")
	}

	devices := f.issuer.deviceForm.Load()

	_, stderr, code := f.run("", "login", "--allow-file-storage")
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
	f.login()

	// The environment's issuer changed since that sign-in was replaced.
	name := credentials.Service + "/session-qa-revoke"
	f.ring.secrets[name] = strings.Replace(f.ring.secrets[name], `"issuer":"`+f.gateway.URL,
		`"issuer":"https://other.example`, 1)

	f.issuer.revokeStatus.Store(0)

	before := len(listOf(&f.issuer.revoked))

	f.login()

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
