package cli_test

import (
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestPlainLoginAdoptsAnotherTerminalsApprovalWhilePolling(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.pending.Store(1)

	var winner string

	f.beforePoll = func() {
		if f.issuer.polls.Load() == 1 {
			f.beforePoll = nil
			f.login()
			winner = f.session()
		}
	}

	stdout, _, code := f.run("", "login")
	if code != 0 || !strings.Contains(stdout, issuerEmail) || winner == "" || f.session() != winner ||
		f.issuer.redemptions.Load() != 1 || f.issuer.revokes.Load() != 0 {
		t.Fatalf("the waiting terminal did not reuse the completed approval: exit %d", code)
	}
}

func TestPlainLoginCannotReplaceAnIdentityStoredDuringRedemption(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	var winner, lateToken string

	f.now = func() time.Time {
		if f.issuer.redemptions.Load() == 1 && lateToken == "" {
			lateToken = f.issuer.refreshToken()
			f.login()
			winner = f.session()
		}

		return time.Now()
	}

	_, stderr, code := f.run("", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "sign-in changed") ||
		winner == "" || f.session() != winner || f.issuer.redemptions.Load() != 2 ||
		!slices.Equal(listOf(&f.issuer.revoked), []string{lateToken}) {
		t.Fatalf("late approval replaced the first sign-in or revoked the wrong grant: %d", code)
	}
}

func TestHepmStopsOnANewSignIn(t *testing.T) {
	t.Parallel()
	checkBridgeStops(t, false)
}

func TestHepmStopsOnWorkspaceSwitchWithValidToken(t *testing.T) {
	t.Parallel()
	checkBridgeStops(t, true)
}

func checkBridgeStops(t *testing.T, switchWorkspace bool) {
	t.Helper()

	f := newFixture(t)
	newFakeAccounts(t, f)
	// Private files stand in for the OS credential store: two hep processes use it at once.
	f.keyringDown = true
	f.login()

	var (
		first, relogged, other atomic.Bool
		firstToken             atomic.Pointer[string]
	)

	answered := make(chan struct{})

	f.hepm = echoHepm(t, f.issuer, func(auth string) bool {
		firstToken.CompareAndSwap(nil, &auth)

		switch {
		case auth != *firstToken.Load():
			other.Store(true)

			return false
		case relogged.Load():
			if switchWorkspace {
				other.Store(true)
			}

			return !switchWorkspace
		}

		if first.CompareAndSwap(false, true) {
			defer close(answered)
		}

		return false
	}).URL

	stdin, input := io.Pipe()
	f.stdin = stdin

	type result struct {
		stdout, stderr string
		code           int
	}

	done := make(chan result, 1)

	go func() {
		stdout, stderr, code := f.run("", "mcp", "serve", "--server", "hepm", "--auth", "login")
		done <- result{stdout, stderr, code}
	}()

	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first request was not answered")
	}

	if switchWorkspace {
		f.mustRun("", "workspaces", "use", "Delta")
	} else {
		f.login("--replace")
	}

	relogged.Store(true)

	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	var served result

	select {
	case served = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not stop")
	}

	if err := input.Close(); err != nil {
		t.Fatal(err)
	}

	if served.code != int(exit.Auth) || !strings.Contains(served.stdout, `"id":2,"error"`) ||
		!strings.Contains(served.stdout, "sign-in changed") || other.Load() {
		t.Fatalf("serve across a new sign-in = %d, %q, %q (sent under it: %v)", served.code, served.stdout,
			served.stderr, other.Load())
	}
}

// replaceTwice signs in three times with the issuer refusing to revoke, leaving the first
// two sign-ins recorded to revoke later; it returns their refresh tokens.
func replaceTwice(f *fixture) []string {
	f.t.Helper()

	f.login()
	tokens := []string{f.issuer.refreshToken()}

	f.issuer.revokeStatus.Store(503)
	f.login("--replace")
	tokens = append(tokens, f.issuer.refreshToken())
	f.login("--replace")

	for _, token := range tokens {
		if !strings.Contains(f.pendingRevoke(), `"`+token+`"`) {
			f.t.Fatalf("the replaced sign-in %s is not recorded to revoke", token)
		}
	}

	return tokens
}

// TestPendingRevokesOutliveAnEndedSignIn: the replaced sign-ins still to revoke are kept
// apart from the active one: the issuer ending that one deletes it, not them, and the next
// sign-in revokes them.
func TestPendingRevokesOutliveAnEndedSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	replaced := replaceTwice(f)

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

	for _, token := range replaced {
		if !strings.Contains(f.pendingRevoke(), `"`+token+`"`) {
			t.Fatalf("ending the active sign-in dropped %s, still to revoke", token)
		}
	}

	f.issuer.revokeStatus.Store(0)

	before := len(listOf(&f.issuer.revoked))

	f.login()

	revoked := listOf(&f.issuer.revoked)[before:]
	if !slices.Contains(revoked, replaced[0]) || !slices.Contains(revoked, replaced[1]) || f.pendingRevoke() != "" {
		t.Fatalf("the next sign-in revoked %q", revoked)
	}
}

// TestMintRevokeBudget: revoking replaced sign-ins while minting shares one small budget,
// so an issuer that does not answer never holds a harness's helper past its timeout; what
// is left stays recorded.
func TestMintRevokeBudget(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	replaced := replaceTwice(f)

	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")
	f.issuer.revokeStatus.Store(0)
	f.issuer.revokeHangs.Store(true)
	f.shift(14 * time.Minute)

	start := time.Now()

	if _, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hepinfra.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code != 0 {
		t.Fatalf("token with the issuer not answering revocations = %d", code)
	}

	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("minting took %s", elapsed)
	}

	for _, token := range replaced {
		if !strings.Contains(f.pendingRevoke(), `"`+token+`"`) {
			t.Fatalf("%s, never confirmed revoked, was dropped", token)
		}
	}
}

// TestLoginRefusesALockedKeyring: with file storage opted in, a credential store that
// does not answer after hep kept its sign-in there may be locked, not absent: `hep login`
// refuses rather than shadow that sign-in with a file, unrevoked.
func TestLoginRefusesALockedKeyring(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	devices := f.issuer.deviceForm.Load()
	f.keyringDown = true

	_, stderr, code := f.run("", "login")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices || f.exists(".local/state/hep/session/credentials/session-qa.hepinfra.dev.secret") {
		t.Fatalf("login with the keyring locked = %d, %q", code, stderr)
	}
}

// TestLogoutRevokesTheCurrentSignInFirst: logout revokes the active sign-in before the
// replaced ones still to revoke.
func TestLogoutRevokesTheCurrentSignInFirst(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	replaced := replaceTwice(f)
	current := f.issuer.refreshToken()

	f.issuer.revokeStatus.Store(0)

	before := len(listOf(&f.issuer.revoked))

	f.mustRun("", "logout")

	if revoked := listOf(&f.issuer.revoked)[before:]; len(revoked) != 3 || revoked[0] != current ||
		!slices.Contains(revoked, replaced[0]) || !slices.Contains(revoked, replaced[1]) ||
		f.pendingRevoke() != "" || f.session() != "" {
		t.Fatalf("logout revoked %q (current %s)", revoked, current)
	}
}

// TestLogoutKeepsWhatTheIssuerDidNotRevoke: a logout that revoked the active sign-in but
// not the replaced ones deletes the active one, keeps them, and says so.
func TestLogoutKeepsWhatTheIssuerDidNotRevoke(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	replaced := replaceTwice(f)

	// The issuer revokes the active sign-in, then stops confirming.
	var calls atomic.Int64

	status := func() int64 {
		if calls.Add(1) > 1 {
			return 503
		}

		return 0
	}
	f.issuer.revokeStatusOf.Store(&status)

	stdout, stderr, code := f.run("", "logout")
	if code == 0 || f.session() != "" || !strings.Contains(stderr, "tries again") {
		t.Fatalf("logout leaving replaced sign-ins = %d, %q, %q", code, stdout, stderr)
	}

	for _, token := range replaced {
		if !strings.Contains(f.pendingRevoke(), `"`+token+`"`) {
			t.Fatalf("%s, never confirmed revoked, was dropped", token)
		}
	}
}
