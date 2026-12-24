package cli_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// echoHepm is a fake hepm data plane answering every POST under a valid hepm-data token
// with an empty tool list for the request's own id; refuse decides which bearers get a 401.
func echoHepm(t *testing.T, issuer *fakeIssuer, refuse func(auth string) bool) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)

			return
		}

		var request struct {
			ID json.RawMessage `json:"id"`
		}

		auth := r.Header.Get("Authorization")
		if sonic.Unmarshal(body, &request) != nil || refuse(auth) || !issuer.validAccess(auth, hepmAudience) {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err = w.Write(
			[]byte(`{"jsonrpc":"2.0","id":` + string(request.ID) + `,"result":{"tools":[]}}`),
		); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	return server
}

// TestHepmConcurrentRefusalsRenewOnce: two requests refused with the same token renew it
// once: the second, refused after the first published the replacement, sends that one
// instead of minting again.
func TestHepmConcurrentRefusalsRenewOnce(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")

	var (
		first            atomic.Pointer[string]
		arrived, refused atomic.Int64
	)

	// both closes when the second request arrives with the first token, replaced when the
	// replacement token does.
	both, replaced := make(chan struct{}), make(chan struct{})

	var closed atomic.Bool

	f.hepm = echoHepm(t, f.issuer, func(auth string) bool {
		first.CompareAndSwap(nil, &auth)

		if auth != *first.Load() {
			if closed.CompareAndSwap(false, true) {
				close(replaced)
			}

			return false
		}

		// Requests run concurrently. The first refusal waits until the second request also
		// sent the first token, so the first can't renew before the second starts; the
		// second refusal waits until the replacement was sent.
		wait := func(ready <-chan struct{}, what string) {
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Error(what)
			}
		}

		switch arrived.Add(1) {
		case 1:
			wait(both, "the second request never sent the first token")
		case 2:
			close(both)
			wait(replaced, "the replacement token never arrived")
		}

		refused.Add(1)

		return true
	}).URL

	refreshes := f.issuer.refreshes.Load()

	stdout, stderr, code := f.run(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"+
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n", "mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != 0 || strings.Count(stdout, `"result":{"tools":[]}`) != 2 {
		t.Fatalf("serve = %d, %q, %q", code, stdout, stderr)
	}

	if got := f.issuer.refreshes.Load() - refreshes; got != 1 || refused.Load() != 2 {
		t.Fatalf("%d refreshes after %d refusals; want 1 after 2", got, refused.Load())
	}
}

// TestHepmNotGrantedWhileServing: a product turned off while its server runs answers the
// request with the not-granted message and the way back, not a generic failure, and the
// server stops (exit 5): only a new sign-in lifts it.
func TestHepmNotGrantedWhileServing(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")

	var turnedOff atomic.Bool

	f.hepm = echoHepm(t, f.issuer, func(string) bool { return turnedOff.Load() }).URL

	// hepm is turned off: its server refuses the token it holds, and the issuer refuses to
	// mint another.
	f.issuer.refuse(hepmAudience)
	turnedOff.Store(true)

	stdout, stderr, code := f.run(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n",
		"mcp", "serve", "--server", "hepm", "--auth", "login")

	var answer struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}

	if code != int(exit.Auth) || sonic.UnmarshalString(strings.TrimSpace(stdout), &answer) != nil ||
		!strings.Contains(answer.Error.Message, "hepos MCP Gateway is unavailable") ||
		!strings.Contains(answer.Error.Message, "hep workspaces use") ||
		!strings.Contains(stderr, "hepos MCP Gateway is unavailable") {
		t.Fatalf("serve after hepm was turned off = %d, %q, %q", code, stdout, stderr)
	}

	if strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
		t.Fatal("serve printed a token")
	}
}

// An interrupt during the first on-demand token exchange still saves the
// rotated credential for the next command.
func TestLazyMintStoresRotationOnInterrupt(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	f.ctx = ctx

	interrupt := func() { cancel() }
	f.issuer.onRefresh.Store(&interrupt)

	_, _, code := f.run(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n",
		"mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != int(exit.Interrupted) {
		t.Fatalf("interrupted mint = %d", code)
	}

	if f.issuer.refreshes.Load() != 1 || !strings.Contains(f.session(), f.issuer.refreshToken()) ||
		f.issuer.ended.Load() {
		t.Fatalf("%d refreshes after the interrupt; stored the last refresh token: %v", f.issuer.refreshes.Load(),
			strings.Contains(f.session(), f.issuer.refreshToken()))
	}
}

// The first request for an uncached product detects a shared sign-in the
// issuer has ended and discards the credential and cached access tokens.
func TestLazyMintDropsEndedSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	end := func() { f.issuer.ended.Store(true) }
	f.issuer.onRefresh.Store(&end)

	_, stderr, code := f.run(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n",
		"mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != int(exit.Auth) || f.session() != "" || !strings.Contains(stderr, "hep login --env qa") {
		t.Fatalf("mint whose sign-in ended = %d, %q (stored %v)", code, stderr, f.session() != "")
	}

	for _, id := range []string{"gateway", "hepm", "registry"} {
		if f.cachedToken(id) != "" {
			t.Fatalf("the ended sign-in's %s token was kept", id)
		}
	}
}

// TestHepmUninstallLogoutWithoutKeyring: with no OS keyring and file storage opted in,
// uninstall --logout of a login-mode hepm signs hep out; the key it never had does not
// stop it.
func TestHepmUninstallLogoutWithoutKeyring(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()
	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")

	token := f.issuer.refreshToken()

	stdout, stderr, code := f.run("", "uninstall", "hepm", "--yes", "--logout")
	if code != 0 || !strings.Contains(stdout, "Signed hep out") ||
		f.exists(".local/state/hep/session/credentials/session-qa.hep.dev.secret") ||
		!slices.Contains(listOf(&f.issuer.revoked), token) {
		t.Fatalf("uninstall --logout without a keyring = %d, %q, %q", code, stdout, stderr)
	}
}

// TestLoginKeepsTheUnrevokedSignIn: a replaced sign-in the issuer did not confirm signing
// out stays recorded apart from the new one and is signed out under the lock of the next
// mint.
func TestLoginKeepsTheUnrevokedSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	previous := f.issuer.refreshToken()

	f.issuer.revokeStatus.Store(503)
	f.login("--replace")

	if !strings.Contains(f.pendingRevoke(), `"token":"`+previous+`"`) ||
		strings.Contains(f.session(), `"`+previous+`"`) {
		t.Fatal("the replaced sign-in the issuer did not sign out was dropped")
	}

	f.issuer.revokeStatus.Store(0)
	f.shift(14 * time.Minute)

	if _, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code != 0 {
		t.Fatalf("token = %d", code)
	}

	if revoked := listOf(&f.issuer.revoked); revoked[len(revoked)-1] != previous ||
		f.pendingRevoke() != "" {
		t.Fatalf("the replaced sign-in was not signed out on the next mint: %q", revoked)
	}
}

// TestLogoutRevokesTheUnrevokedSignIn: logout also signs out a replaced sign-in still
// pending, and keeps everything while the issuer does not confirm it.
func TestLogoutRevokesTheUnrevokedSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	previous := f.issuer.refreshToken()

	f.issuer.revokeStatus.Store(503)
	f.login("--replace")

	if _, _, code := f.run("", "logout"); code == 0 || f.session() == "" {
		t.Fatalf("logout with the issuer down = %d", code)
	}

	f.issuer.revokeStatus.Store(0)

	before := len(listOf(&f.issuer.revoked))

	f.mustRun("", "logout")

	// Both the replaced sign-in and the current one are revoked now.
	if revoked := listOf(&f.issuer.revoked)[before:]; !slices.Contains(revoked, previous) || len(revoked) != 2 ||
		f.session() != "" {
		t.Fatalf("logout did not sign out the replaced sign-in: %q", revoked)
	}
}

// TestLoginRefusesAnUnreadableSignIn: when the OS credential store answers but cannot read
// the stored sign-in now, `hep login` refuses before the device code: a new sign-in would
// orphan the old one.
func TestLoginRefusesAnUnreadableSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	devices := f.issuer.deviceForm.Load()
	f.unreadable = "session-qa.hep.dev"

	_, stderr, code := f.run("", "login")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "unlock the OS credential store") ||
		f.issuer.deviceForm.Load() != devices {
		t.Fatalf("login over an unreadable sign-in = %d, %q", code, stderr)
	}
}
