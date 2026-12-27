package cli_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// TestLoginDeviceGrant: `hep login` runs the device grant as the device
// client hep for hepos Accounts, redeems the code for the same audience,
// stores one sign-in without probing other audiences, and prints no token.
func TestLoginDeviceGrant(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.pending.Store(2)

	stdout, stderr := f.login()

	if !strings.Contains(stderr, userCode) || !strings.Contains(stderr, f.gateway.URL+"/device?user_code="+userCode) {
		t.Fatalf("login did not show the code: %q", stderr)
	}

	if !strings.Contains(stdout, issuerEmail) || !strings.Contains(stdout, issuerWorkspace) {
		t.Fatalf("login did not say who signed in: %q", stdout)
	}

	form := *f.issuer.deviceForm.Load()
	for name, want := range map[string]string{
		"client_id": "hep", "scope": "openid profile email", "hep_device_name": "devbox",
	} {
		if form.Get(name) != want {
			t.Fatalf("device authorization %s = %q, want %q", name, form.Get(name), want)
		}
	}

	if form.Get("resource") != accountsAudience {
		t.Fatal("the device authorization did not request hepos Accounts")
	}

	if f.issuer.polls.Load() != 3 || f.issuer.redemptions.Load() != 1 {
		t.Fatalf("polled %d times, redeemed %d", f.issuer.polls.Load(), f.issuer.redemptions.Load())
	}

	// Every poll names the first audience. The successful redemption does
	// not probe any other resource.
	want := []string{accountsAudience, accountsAudience, accountsAudience}
	if got := listOf(&f.issuer.resources); !slices.Equal(got, want) {
		t.Fatalf("resources = %q, want %q", got, want)
	}

	if !strings.Contains(stdout, "checked on demand") || strings.Contains(stdout, "granted") {
		t.Fatalf("login assumed product access: %s", stdout)
	}

	if !strings.Contains(f.session(), f.issuer.refreshToken()) || strings.Contains(stdout+stderr, "rt-") ||
		strings.Contains(stdout+stderr, ".sig") {
		t.Fatal("the sign-in was not stored, or a token was printed")
	}

	var cached struct {
		Token string `json:"token"`
	}

	if sonic.Unmarshal([]byte(f.cachedToken("accounts")), &cached) != nil ||
		!f.issuer.validAccess("Bearer "+cached.Token, accountsAudience) {
		t.Fatal("login did not cache the access token from the successful redemption")
	}

	if strings.Contains(f.session(), cached.Token) || f.cachedToken("todo") != "" {
		t.Fatal("the sign-in holds an access token, or login cached an unrequested audience")
	}

	// --json says the same, without tokens.
	stdout, _, code := f.run("", "login", "--json")

	var report struct {
		Subject   string `json:"subject"`
		Workspace string `json:"workspace"`
		Storage   string `json:"storage"`
		Products  []struct {
			ID string `json:"id"`
		} `json:"products"`
		Replaced bool `json:"replaced"`
	}

	if code != 0 || sonic.Unmarshal([]byte(stdout), &report) != nil || report.Subject != issuerSubject ||
		report.Workspace != issuerWorkspace || report.Storage != "keyring" || report.Replaced ||
		len(report.Products) != len(hepAudiences) || strings.Contains(stdout, `"granted"`) ||
		report.Products[7].ID != "brain" || strings.Contains(stdout, "rt-") {
		t.Fatalf("login --json = %d, %q", code, stdout)
	}
}

// TestLoginOpensTheBrowser: hep login opens the approval page, with its code
// filled in, and still shows the address and code for a browser elsewhere.
// --no-browser, an SSH session, a Linux session without a display, or an
// opener that fails leave the address to open by hand.
func TestLoginOpensTheBrowser(t *testing.T) {
	t.Parallel()

	page := func(f *fixture) string { return f.gateway.URL + "/device?user_code=" + userCode }

	type browserCase struct {
		env      config.Source
		name     string
		args     []string
		fail     bool
		tried    bool
		wantOpen bool
	}

	cases := []browserCase{
		{name: "desktop", env: config.Source{"DISPLAY": ":0"}, tried: true, wantOpen: true},
		{name: "wayland", env: config.Source{"WAYLAND_DISPLAY": "wayland-0"}, tried: true, wantOpen: true},
		{name: "wsl without a display", env: config.Source{"WSL_DISTRO_NAME": "Ubuntu"}, tried: true, wantOpen: true},
		{name: "wsl over ssh", env: config.Source{"WSL_DISTRO_NAME": "Ubuntu", "SSH_TTY": "/dev/pts/1"}},
		{name: "--no-browser", env: config.Source{"DISPLAY": ":0"}, args: []string{"--no-browser"}},
		{name: "ssh", env: config.Source{"DISPLAY": ":0", "SSH_CONNECTION": "10.0.0.1 50000 10.0.0.2 22"}},
		{name: "opener fails", env: config.Source{"DISPLAY": ":0"}, fail: true, tried: true},
	}
	if runtime.GOOS == "linux" {
		cases = append(cases, browserCase{name: "no display", env: config.Source{}})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.env = tc.env

			var opened []string

			f.openURL = func(_ context.Context, address string) error {
				opened = append(opened, address)

				if tc.fail {
					return errors.New("no browser")
				}

				return nil
			}

			_, stderr := f.login(tc.args...)

			if tc.tried != (len(opened) == 1) || (tc.tried && opened[0] != page(f)) {
				t.Fatalf("opened %q", opened)
			}

			if !strings.Contains(stderr, page(f)) || !strings.Contains(stderr, userCode) ||
				strings.Contains(stderr, "hep opened that page") != tc.wantOpen {
				t.Fatalf("login showed:\n%s", stderr)
			}
		})
	}
}

// TestLoginShowsTheCodeBeforeOpening: the address and code are on screen
// while the opener is still at work, however long it takes.
func TestLoginShowsTheCodeBeforeOpening(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.env = config.Source{"DISPLAY": ":0"}

	release := make(chan struct{})
	f.openURL = func(ctx context.Context, _ string) error {
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	term := f.openTTY()
	done := term.start(f, "login")
	term.expect("and confirm the code " + userCode)
	close(release)
	term.expect("hep opened that page in your browser.")

	if code := term.exit(done); code != 0 {
		t.Fatalf("login = %d", code)
	}
}

func TestLoginReusesIdentityWithoutProductAccess(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.issuer.refuse(gatewayAudience)
	f.login()

	f.shift(time.Hour)
	f.issuer.ttl.Store(300)

	for range 10 {
		stdout, stderr := f.login()
		if strings.Contains(stderr, userCode) || !strings.Contains(stdout, issuerEmail) ||
			!strings.Contains(stdout, issuerWorkspace) {
			t.Fatal("a terminal prompted again or lost the original identity")
		}
	}

	if f.issuer.redemptions.Load() != 1 || f.issuer.revokes.Load() != 0 ||
		f.issuer.refreshes.Load() != 1 || f.issuer.refreshForm.Load().Get("resource") != accountsAudience {
		t.Fatal("login replaced the identity or checked a product instead of hepos Accounts")
	}

	f.shift(2 * time.Hour)
	f.issuer.ended.Store(true)

	if _, stderr := f.login(); !strings.Contains(stderr, userCode) || f.issuer.redemptions.Load() != 2 {
		t.Fatal("an ended session did not start a new sign-in")
	}
}

func TestLoginDoesNotReplaceSessionOnAudienceRefusal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	previous := f.session()
	f.shift(time.Hour)
	f.issuer.refuse(accountsAudience)

	_, stderr, code := f.run("", "login")
	if code == 0 || strings.Contains(stderr, userCode) || f.issuer.redemptions.Load() != 1 ||
		f.issuer.revokes.Load() != 0 || previous != f.session() {
		t.Fatal("an audience refusal was treated as signed out")
	}

	token := f.mustRun("", "gateway", "token", "--realm=qa.hep.dev",
		"--harness", "claude-code", "--auth", "login")
	if !f.issuer.validAccess("Bearer "+token, gatewayAudience) {
		t.Fatal("a refusal for one audience blocked a permitted command")
	}
}

func TestLoginRevokesThePreviousSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	previous := f.issuer.refreshToken()

	if f.issuer.revokes.Load() != 0 {
		t.Fatal("a first sign-in revoked something")
	}

	f.login("--replace")

	form := f.issuer.revokeForm.Load()
	if form == nil || form.Get("token") != previous || form.Get("client_id") != "hep" ||
		form.Get("token_type_hint") != "refresh_token" || f.issuer.revokes.Load() != 1 {
		t.Fatalf("the previous sign-in was not revoked: %v", form)
	}

	// The new sign-in is the stored one, and still works.
	if !strings.Contains(f.session(), f.issuer.refreshToken()) || strings.Contains(f.session(), `"`+previous+`"`) ||
		f.issuer.ended.Load() {
		t.Fatal("the new sign-in was not kept")
	}

	// A revocation the issuer does not confirm is a warning: the new
	// sign-in stays.
	f.issuer.revokeStatus.Store(503)

	_, stderr, code := f.run("", "login", "--replace")
	if code != 0 || !strings.Contains(stderr, "did not confirm signing out the earlier sign-in; hep keeps it") ||
		!strings.Contains(f.session(), f.issuer.refreshToken()) {
		t.Fatalf("login with the revocation refused = %d, %q", code, stderr)
	}
}

func TestLoginWithoutProducts(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.refuse(hepAudiences...)
	f.login()

	if f.issuer.redemptions.Load() != 1 || !slices.Equal(listOf(&f.issuer.resources), []string{accountsAudience}) ||
		f.cachedToken("gateway") != "" {
		t.Fatal("login assumed product access or probed products")
	}
}

func TestMintInvalidTargetKeepsTheSignIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.issuer.refuse(gatewayAudience)
	f.shift(14 * time.Minute)

	current := f.issuer.refreshToken()

	_, stderr, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	if code != int(exit.Auth) || !strings.Contains(stderr, "hepos Gateway is unavailable") ||
		strings.Contains(stderr, "--replace") || !strings.Contains(stderr, "workspaces use") {
		t.Fatalf("token after the Gateway was turned off = %d, %q", code, stderr)
	}

	if f.issuer.refreshToken() != current || f.issuer.ended.Load() || !strings.Contains(f.session(), current) {
		t.Fatal("an invalid target rotated or ended the sign-in")
	}

	f.issuer.refuse()

	token := f.mustRun("", "gateway", "token", "--realm=qa.hep.dev", "--harness", "claude-code", "--auth", "login")
	if !f.issuer.validAccess("Bearer "+token, gatewayAudience) || f.issuer.redemptions.Load() != 1 {
		t.Fatal("reenabling the product did not restore access on the same sign-in")
	}
}

// TestMintSerializedByTheSessionLock: helpers started together with an
// expired access token refresh once: each takes the session lock and reads
// the stored sign-in again, so no refresh token is presented twice.
func TestMintSerializedByTheSessionLock(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	// A private file stands in for the OS credential store, which every
	// process reads and writes on its own.
	f.keyringDown = true
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.shift(14 * time.Minute)

	refreshes := f.issuer.refreshes.Load()

	const helpers = 10

	var (
		wait   sync.WaitGroup
		tokens [helpers]string
		codes  [helpers]int
	)

	for n := range helpers {
		wait.Go(func() {
			tokens[n], _, codes[n] = f.run(
				"",
				"gateway",
				"token",
				"--realm=qa.hep.dev",
				"--harness",
				"claude-code",
				"--auth",
				"login",
			)
		})
	}

	wait.Wait()

	for n := range helpers {
		if codes[n] != 0 || tokens[n] != tokens[0] || !f.issuer.validAccess("Bearer "+tokens[n], gatewayAudience) {
			t.Fatalf("helper %d = %d", n, codes[n])
		}
	}

	if f.issuer.refreshes.Load() != refreshes+1 || f.issuer.reused.Load() != 0 || f.issuer.ended.Load() {
		t.Fatalf("%d refreshes, %d reused tokens, ended %v", f.issuer.refreshes.Load()-refreshes,
			f.issuer.reused.Load(), f.issuer.ended.Load())
	}

	if !strings.Contains(
		f.read(".local/state/hep/session/credentials/session-qa.hep.dev.secret"),
		f.issuer.refreshToken(),
	) {
		t.Fatal("the rotated refresh token was not stored")
	}
}

// TestLoginWithoutKeyringKeepsTokensInFiles: without an OS keyring, login
// keeps the sign-in and its cached tokens in private files, and refreshes
// it there.
func TestLoginWithoutKeyringKeepsTokensInFiles(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.login()

	stored := ".local/state/hep/session/credentials/session-qa.hep.dev.secret"

	for _, rel := range []string{stored, ".local/state/hep/session/credentials/session-qa.hep.dev-accounts.secret"} {
		info, err := os.Stat(f.path(rel))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s is not a private file: %v", rel, err)
		}
	}

	if !strings.Contains(f.read(stored), f.issuer.refreshToken()) {
		t.Fatal("the sign-in file does not hold the refresh token")
	}

	// The helper refreshes it in the file.
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.shift(14 * time.Minute)

	if token, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code != 0 ||
		token == "" ||
		!strings.Contains(f.read(stored), f.issuer.refreshToken()) {
		t.Fatalf("token from the file = %d", code)
	}
}

// TestLoginRefused: a refused sign-in stores nothing.
func TestLoginRefused(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.deny.Store(true)

	_, stderr, code := f.run("", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "refused") || f.session() != "" {
		t.Fatalf("refused login = %d, %q", code, stderr)
	}
}

// TestLoginRefusesForeignEndpoints: discovery naming an endpoint on another
// origin is refused before anything is posted.
func TestLoginRefusesForeignEndpoints(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.base = "https://evil.example"

	_, stderr, code := f.run("", "login")
	if code == 0 || !strings.Contains(stderr, "another origin") || f.issuer.deviceForm.Load() != nil {
		t.Fatalf("login = %d, %q", code, stderr)
	}
}

// TestLogoutRevokes: logout revokes the refresh token at the issuer and
// deletes the sign-in with its cached tokens, naming what used it.
func TestLogoutRevokes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")

	token := f.issuer.refreshToken()

	stdout := f.mustRun("", "logout")
	if f.session() != "" || !strings.Contains(stdout, "Signed hep out of hepos (QA)") ||
		!strings.Contains(stdout, "Claude Code (hepos Gateway) will ask for a sign-in until you run `hep login") {
		t.Fatalf("logout = %q", stdout)
	}

	for _, id := range []string{"gateway", "hepm", "registry"} {
		if f.cachedToken(id) != "" {
			t.Fatalf("logout left the cached %s token", id)
		}
	}

	form := *f.issuer.revokeForm.Load()
	if form.Get("token") != token || form.Get("client_id") != "hep" ||
		form.Get("token_type_hint") != "refresh_token" {
		t.Fatalf("revoke form = %v", form)
	}

	if stdout = f.mustRun("", "logout"); !strings.Contains(stdout, "hep was not signed in") {
		t.Fatalf("second logout = %q", stdout)
	}
}

// TestLogoutDeletesTheChatTokenOfAnOlderHep: hep has no Chat commands, but
// logout still deletes the Chat token an older hep cached with the sign-in.
func TestLogoutDeletesTheChatTokenOfAnOlderHep(t *testing.T) {
	t.Parallel()

	const cached = `{"token":"fixture-chat-token"}`

	t.Run("keyring", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.login()
		f.ring.secrets[credentials.Service+"/session-qa.hep.dev-chat"] = cached
		f.mustRun("", "logout")

		if f.cachedToken("chat") != "" {
			t.Error("logout left the cached Chat token in the credential store")
		}
	})

	t.Run("file", func(t *testing.T) {
		t.Parallel()

		f := newFixture(t)
		f.keyringDown = true
		f.login()

		file := ".local/state/hep/session/credentials/session-qa.hep.dev-chat.secret"
		f.writeMode(file, cached, 0o600)
		f.mustRun("", "logout")

		if _, err := os.Lstat(f.path(file)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("logout left the cached Chat token's file: %v", err)
		}
	})
}

// hepmServer is a fake hepm data plane that accepts hep's hepm-data tokens
// (with the mcp scope) and answers initialize. refuse makes it answer 401 to
// the next request, and denyOnce 403 access_denied (a token it knows whose
// workspace does not grant the request).
type hepmServer struct {
	*httptest.Server
	issuer     *fakeIssuer
	authorized atomic.Int64
	refuse     atomic.Bool
	denyOnce   atomic.Bool
	// sessions makes initialize open a session (Mcp-Session-Id), and
	// denyReopen turns hepm off at the second initialize, a session reopened
	// under a renewed token: it is answered 403 access_denied, and every
	// later refresh for hepm is refused.
	sessions, denyReopen atomic.Bool
	initializes          atomic.Int64
	seen                 atomic.Pointer[[]string]
}

// denyAccess answers 403 access_denied, an RFC 9457 problem with no
// challenge, as a resource server does for a token it knows but whose
// workspace does not grant the request.
func denyAccess(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)

	if _, err := w.Write([]byte(`{"type":"about:blank","title":"Forbidden","status":403,` +
		`"code":"access_denied","detail":"access_denied"}`)); err != nil {
		t.Error(err)
	}
}

func newHepmServer(t *testing.T, issuer *fakeIssuer) *hepmServer {
	t.Helper()

	h := &hepmServer{issuer: issuer}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		auth := r.Header.Get("Authorization")
		appendTo(&h.seen, auth)

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		initialize := strings.Contains(string(body), `"method":"initialize"`)
		if initialize && h.initializes.Add(1) > 1 && h.denyReopen.Load() {
			issuer.refuse(hepmAudience)
			denyAccess(t, w)

			return
		}

		if h.denyOnce.CompareAndSwap(true, false) {
			denyAccess(t, w)

			return
		}

		claims, _ := claimsOf(strings.TrimPrefix(auth, "Bearer "))
		if h.refuse.CompareAndSwap(true, false) || !issuer.validAccess(auth, hepmAudience) ||
			!slices.Contains(strings.Fields(claims.Scope), "mcp") {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		h.authorized.Add(1)
		w.Header().Set("Content-Type", "application/json")

		if initialize && h.sessions.Load() {
			w.Header().Set("Mcp-Session-Id", "s-"+strconv.FormatInt(h.initializes.Load(), 10))
		}

		if _, err := w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",` +
			`"capabilities":{},"serverInfo":{"name":"hepm","version":"1"}}}`)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(h.Close)

	return h
}

const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"

// TestHepmLoginMode: the stdio server of a login-mode install sends a hepm-data token (never another audience's) minted from
// that sign-in, and after a 401 one it has not sent before.
func TestHepmLoginMode(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	hepm := newHepmServer(t, f.issuer)
	f.hepm = hepm.URL
	f.login()

	f.hadHepm("login", "codex")

	stdout, stderr, code := f.run(initialize, "mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"hepm"`) || hepm.authorized.Load() != 1 {
		t.Fatalf("serve = %d, %q, %q", code, stdout, stderr)
	}

	// A token the server refuses is replaced by a new one.
	hepm.refuse.Store(true)

	stdout, stderr, code = f.run(initialize, "mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"hepm"`) || hepm.authorized.Load() != 2 {
		t.Fatalf("serve after a 401 = %d, %q, %q", code, stdout, stderr)
	}

	seen := listOf(&hepm.seen)
	if len(seen) != 3 || seen[1] == seen[2] || seen[0] != seen[1] {
		t.Fatalf("the refused token was sent again: %d requests", len(seen))
	}

	if strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
		t.Fatal("serve printed a token")
	}

	var status struct {
		Hepm struct {
			SignIn struct {
				SignedIn bool `json:"signed_in"`
			} `json:"sign_in"`
			Installs []struct {
				Auth string `json:"auth"`
			} `json:"installs"`
		} `json:"hepm"`
	}

	stdout = f.mustRun("", "status", "--json")
	if sonic.Unmarshal([]byte(stdout), &status) != nil || !status.Hepm.SignIn.SignedIn ||
		strings.Contains(stdout, `"granted"`) || len(status.Hepm.Installs) != 1 ||
		status.Hepm.Installs[0].Auth != "login" {
		t.Fatalf("status --json = %s", stdout)
	}
}

// TestHepmNotGranted: a sign-in without hepm stops its server at once with
// the way back, while the Gateway's helper still works.
func TestHepmNotGranted(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	hepm := newHepmServer(t, f.issuer)
	f.hepm = hepm.URL
	f.issuer.refuse(hepmAudience)
	f.login()

	_, stderr, code := f.run(initialize, "mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hepos MCP Gateway is unavailable") ||
		hepm.authorized.Load() != 0 || len(listOf(&hepm.seen)) != 0 {
		t.Fatalf("serve without hepm = %d, %q", code, stderr)
	}

	f.mustRun("", "install", "--yes", "--harness", "claude-code")

	if token, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code != 0 ||
		!f.issuer.validAccess("Bearer "+token, gatewayAudience) {
		t.Fatalf("the Gateway's token = %d", code)
	}
}

// TestHepmUninstallLogoutSignsOut: hep's sign-in is signed out by the last
// uninstall --logout of any product using it, and kept while another uses
// it.
func TestHepmUninstallLogoutSignsOut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.hadHepm("login", "omp")

	stdout := f.mustRun("", "uninstall", "--harness", "omp", "--yes", "--logout")
	if f.session() == "" || f.issuer.revokes.Load() != 0 ||
		!strings.Contains(stdout, "Kept hep's sign-in: Claude Code (hepos Gateway) still uses it") {
		t.Fatalf("--logout of hepm with the Gateway on hep's sign-in = %q", stdout)
	}

	f.hadHepm("login", "omp")

	stdout = f.mustRun("", "uninstall", "--harness", "claude-code", "--yes", "--logout")
	if f.session() == "" || !strings.Contains(stdout, "Kept hep's sign-in: omp (hepos MCP Gateway) still uses it") {
		t.Fatalf("--logout of the Gateway with hepm on hep's sign-in = %q", stdout)
	}

	stdout = f.mustRun("", "uninstall", "--yes", "--logout")
	if f.session() != "" || f.issuer.revokes.Load() != 1 || !strings.Contains(stdout, "Signed hep out") {
		t.Fatalf("the last --logout = %q", stdout)
	}
}

// TestHepmAccessDeniedRenews: a 403 access_denied the issuer still grants a
// fresh token for (the server's grants lagged) is retried once with a
// token the server was not sent, and the server goes on.
func TestHepmAccessDeniedRenews(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	hepm := newHepmServer(t, f.issuer)
	f.hepm = hepm.URL
	f.login()
	f.serveOnce()
	hepm.denyOnce.Store(true)

	refreshes := f.issuer.refreshes.Load()

	stdout, stderr, code := f.run(initialize, "mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"hepm"`) || hepm.authorized.Load() != 1 ||
		f.issuer.refreshes.Load() != refreshes+1 {
		t.Fatalf("serve after a 403 access_denied = %d, %q, %q", code, stdout, stderr)
	}

	if seen := listOf(&hepm.seen); len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("the denied token was sent again: %d requests", len(seen))
	}
}

// TestHepmReopenDenied: under a session, a renewed token needs the session
// reopened first; when hepm denies that reopen (403 access_denied, hepm
// turned off) the token is renewed once more, and the issuer's refusal ends
// the server with exit 5, as for any request.
func TestHepmReopenDenied(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	hepm := newHepmServer(t, f.issuer)
	f.hepm = hepm.URL
	f.login()
	hepm.sessions.Store(true)
	hepm.denyReopen.Store(true)

	// The clock the running server reads, moved with the issuer's.
	var offset atomic.Int64

	f.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }

	stdin, input := io.Pipe()
	f.stdin = stdin

	// hep's answers, read as a harness reads them. hep binds the session it opened before it
	// answers initialize, so the next request is written only after that answer, not once
	// hepm has sent it.
	answers, output := io.Pipe()
	f.stdout = output
	first := make(chan string, 1)

	go func() {
		lines := bufio.NewReader(answers)
		if line, err := lines.ReadString('\n'); err == nil {
			first <- line
		}

		// The later answers are drained so hep's writes never block.
		if _, err := io.Copy(io.Discard, lines); err != nil {
			t.Error(err)
		}
	}()

	type result struct {
		stdout, stderr string
		code           int
	}

	done := make(chan result, 1)

	go func() {
		stdout, stderr, code := f.run("", "mcp", "serve", "--server", "hepm", "--auth", "login")
		done <- result{stdout, stderr, code}

		if err := output.Close(); err != nil {
			t.Error(err)
		}
	}()

	if _, err := io.WriteString(input, initialize); err != nil {
		t.Fatal(err)
	}

	select {
	case answer := <-first:
		if !strings.Contains(answer, `"serverInfo":{"name":"hepm"`) {
			t.Fatalf("initialize was answered with %q", answer)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("initialize was not answered")
	}

	// The token held nears its end: the next request goes under a renewed
	// one, which needs the session reopened.
	shift := int64(14*time.Minute + 30*time.Second)
	offset.Store(shift)
	f.issuer.offset.Store(shift)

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

	if served.code != int(exit.Auth) || hepm.initializes.Load() != 2 ||
		!strings.Contains(served.stdout, `"id":2,"error"`) ||
		!strings.Contains(served.stdout, "hepos MCP Gateway is unavailable") {
		t.Fatalf("serve with its reopen denied = %d, %q, %q", served.code, served.stdout, served.stderr)
	}
}
