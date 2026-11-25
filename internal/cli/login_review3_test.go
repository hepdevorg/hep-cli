package cli_test

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// TestRevokeListOutlivesTheSessionMarker: the replaced sign-ins still to revoke keep their
// own marker in the OS credential store. Once the active sign-in is gone (and its marker
// with it), a locked keychain still holding that list stops a file sign-in from shadowing
// it, and the list is revoked once the keychain answers again.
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

	// The keychain is locked; the person signs in with file storage, twice.
	f.keyringDown = true
	f.issuer.revokeStatus.Store(0)
	f.login("--allow-file-storage")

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
