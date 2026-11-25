package cli_test

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/harness"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// fakeIssuer is the hepaccount customer issuer on the fixture gateway's
// origin: discovery, the device grant, rotating refresh tokens and
// revocation. Access tokens are unsigned JWTs carrying the display claims.
type fakeIssuer struct {
	t    *testing.T
	base string
	// pending is how many device polls answer authorization_pending first.
	pending atomic.Int64
	polls   atomic.Int64
	// deny answers the device grant with access_denied.
	deny atomic.Bool
	// ttl is the access token lifetime in seconds (900 when zero).
	ttl atomic.Int64
	// offset moves the issuer's clock (nanoseconds), with the fixture's.
	offset atomic.Int64
	// issued numbers the tokens; current is the refresh token still valid,
	// previous the one it replaced and answer what that refresh returned
	// (the 30-second reuse grace returns it again).
	issued, current, previous atomic.Int64
	answer                    atomic.Pointer[map[string]any]
	ended                     atomic.Bool
	// dropRefresh is how many refresh answers to lose after rotating.
	dropRefresh atomic.Int64
	// revokeStatus, when set, is the revocation endpoint's answer.
	revokeStatus atomic.Int64
	// verifyBase, userCode and subject replace what the issuer hands out.
	verifyBase, userCode, subject atomic.Pointer[string]
	// The last form posted to each endpoint.
	deviceForm, refreshForm, revokeForm atomic.Pointer[url.Values]
	refreshes, revokes                  atomic.Int64
}

const (
	issuerSubject   = "user_01"
	issuerEmail     = "dev@example.test"
	issuerWorkspace = "ws_01"
	userCode        = "ABCD-EFGH"
)

func (i *fakeIssuer) clock() time.Time { return time.Now().Add(time.Duration(i.offset.Load())) }

func or(value *string, fallback string) string {
	if value != nil {
		return *value
	}

	return fallback
}

// serve answers the issuer's routes; false for any other path.
func (i *fakeIssuer) serve(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		i.json(w, http.StatusOK, map[string]any{
			"issuer":                        i.base,
			"authorization_endpoint":        i.base + "/oauth/authorize",
			"token_endpoint":                i.base + "/oauth/token",
			"device_authorization_endpoint": i.base + "/oauth/device_authorization",
			"revocation_endpoint":           i.base + "/oauth/revoke",
		})
	case "/oauth/device_authorization":
		form := i.form(r)
		i.deviceForm.Store(&form)

		code, verify := or(i.userCode.Load(), userCode), or(i.verifyBase.Load(), i.base)
		i.json(w, http.StatusOK, map[string]any{
			"device_code": "dc-1", "user_code": code, "verification_uri": verify + "/device",
			"verification_uri_complete": verify + "/device?user_code=" + code, "expires_in": 600, "interval": 1,
		})
	case "/oauth/token":
		i.token(w, i.form(r))
	case "/oauth/revoke":
		form := i.form(r)
		i.revokeForm.Store(&form)
		i.revokes.Add(1)

		if status := i.revokeStatus.Load(); status != 0 {
			w.WriteHeader(int(status))

			return true
		}

		if form.Get("token") == "rt-"+strconv.FormatInt(i.current.Load(), 10) {
			i.ended.Store(true)
		}

		i.json(w, http.StatusOK, map[string]any{})
	default:
		return false
	}

	return true
}

func (i *fakeIssuer) token(w http.ResponseWriter, form url.Values) {
	switch form.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		switch {
		case i.deny.Load():
			i.json(w, http.StatusBadRequest, map[string]any{"error": "access_denied"})
		case i.polls.Add(1) <= i.pending.Load():
			i.json(w, http.StatusBadRequest, map[string]any{"error": "authorization_pending"})
		default:
			i.ended.Store(false)
			i.json(w, http.StatusOK, i.mint(form.Get("client_id")))
		}
	case "refresh_token":
		i.refreshForm.Store(&form)
		i.refreshes.Add(1)

		presented := form.Get("refresh_token")
		answer := i.answer.Load()

		switch {
		case i.ended.Load():
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		case presented == "rt-"+strconv.FormatInt(i.current.Load(), 10):
			i.previous.Store(i.current.Load())
			fresh := i.mint(form.Get("client_id"))
			i.answer.Store(&fresh)
			i.send(w, fresh)
		case answer != nil && presented == "rt-"+strconv.FormatInt(i.previous.Load(), 10):
			// The reuse grace: the successor again.
			i.send(w, *answer)
		default:
			// Replaying a rotated token ends the sign-in.
			i.ended.Store(true)
			i.json(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		}
	default:
		i.json(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
	}
}

// send answers a refresh, or loses the answer (dropRefresh).
func (i *fakeIssuer) send(w http.ResponseWriter, answer map[string]any) {
	if i.dropRefresh.Add(-1) >= 0 {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			i.t.Error("the test server cannot drop an answer")

			return
		}

		conn, _, err := hijacker.Hijack()
		if err != nil {
			i.t.Error(err)

			return
		}

		if err = conn.Close(); err != nil {
			i.t.Error(err)
		}

		return
	}

	i.json(w, http.StatusOK, answer)
}

// mint issues the next access and refresh tokens.
func (i *fakeIssuer) mint(client string) map[string]any {
	n := i.issued.Add(1)
	i.current.Store(n)

	ttl := i.ttl.Load()
	if ttl == 0 {
		ttl = 900
	}

	return map[string]any{
		"access_token": accessToken(client, or(i.subject.Load(), issuerSubject),
			i.clock().Add(time.Duration(ttl)*time.Second), n),
		"token_type": "Bearer", "expires_in": ttl, "refresh_token": "rt-" + strconv.FormatInt(n, 10),
	}
}

func accessToken(client, subject string, exp time.Time, n int64) string {
	payload, err := sonic.Marshal(map[string]any{
		"sub": subject, "email": issuerEmail, "wid": issuerWorkspace, "sid": "hs_01", "client_id": client,
		"aud": "hepg-data", "exp": exp.Unix(),
	})
	if err != nil {
		panic(err)
	}

	encode := base64.RawURLEncoding.EncodeToString

	return encode([]byte(`{"alg":"none","typ":"at+jwt"}`)) + "." + encode(payload) + ".sig" + strconv.FormatInt(n, 10)
}

// validAccess reports whether auth is a Bearer access token this issuer
// issued that has not expired and whose session was not revoked.
func (i *fakeIssuer) validAccess(auth string) bool {
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || i.ended.Load() {
		return false
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}

	body, err := base64.RawURLEncoding.DecodeString(parts[1])

	var claims struct {
		Exp int64 `json:"exp"`
	}

	return err == nil && sonic.Unmarshal(body, &claims) == nil && claims.Exp > i.clock().Unix()
}

// refreshToken is the refresh token the issuer accepts now.
func (i *fakeIssuer) refreshToken() string { return "rt-" + strconv.FormatInt(i.current.Load(), 10) }

func (i *fakeIssuer) form(r *http.Request) url.Values {
	if err := r.ParseForm(); err != nil {
		i.t.Error(err)
	}

	return r.PostForm
}

func (i *fakeIssuer) json(w http.ResponseWriter, status int, value any) {
	body, err := sonic.Marshal(value)
	if err != nil {
		i.t.Error(err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if _, err = w.Write(body); err != nil {
		i.t.Error(err)
	}
}

// session is hep's stored session for qa, "" when none.
func (f *fixture) session() string { return f.ring.secrets[credentials.Service+"/gateway-qa-session"] }

// shift moves the clock of hep and of the issuer by d from now.
func (f *fixture) shift(d time.Duration) {
	f.now = func() time.Time { return time.Now().Add(d) }
	f.issuer.offset.Store(int64(d))
}

// statusFile is the status file (relative to home) of harness's extension
// installed in dir (relative to home).
func (f *fixture) statusFile(harness, dir string) string {
	path := gateway.StatusFile(f.path(".config/hep"), gateway.Profile{Name: "qa"}, harness, f.path(dir))

	return strings.TrimPrefix(path, f.home+"/")
}

// ranMatching reports whether one harness command hep ran contains every
// fragment.
func (f *fixture) ranMatching(fragments ...string) bool {
	return slices.ContainsFunc(*f.ran, func(command string) bool {
		for _, fragment := range fragments {
			if !strings.Contains(command, fragment) {
				return false
			}
		}

		return true
	})
}

// login runs `hep gateway login` and requires it to succeed.
func (f *fixture) login(args ...string) (stdout, stderr string) {
	f.t.Helper()

	stdout, stderr, code := f.run("", append([]string{"gateway", "login"}, args...)...)
	if code != 0 {
		f.t.Fatalf("login = %d, %q, %q", code, stdout, stderr)
	}

	return stdout, stderr
}

// TestGatewayLoginIsTheDefault installs every harness without --auth: each
// gets its login-mode configuration and nothing of key mode, and no key is
// asked for.
func TestGatewayLoginIsTheDefault(t *testing.T) {
	t.Parallel()

	for _, codex := range []string{"codex-cli 0.164.0", "codex-cli 0.172.0"} {
		f := newFixture(t)
		f.codexVersion = codex

		for _, hc := range harnessCases {
			for rel, body := range hc.existing {
				f.write(rel, body)
			}
		}

		before := f.snapshot()

		f.login()

		stdout, stderr, code := f.run("", "gateway", "install", "--yes", "--harness",
			"omp,claude-code,codex,opencode,pi")
		if code != 0 {
			t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
		}

		f.checkExtensions()
		f.checkClaudeLogin()
		f.checkCodexLogin(codex == "codex-cli 0.172.0", stdout)

		// Nothing of key mode: no key stored, no provider in the key-mode
		// files, no key file, no Codex catalog.
		for rel, body := range before {
			if rel == ".claude/settings.json" || rel == ".codex/config.toml" {
				continue
			}

			if got := f.read(rel); got != body {
				t.Fatalf("login mode changed %s:\n%s", rel, got)
			}
		}

		for _, rel := range []string{
			".config/hep/credentials/opencode-hep-qa.key", ".codex/hep-qa.models.json",
		} {
			if f.exists(rel) {
				t.Fatalf("login mode wrote %s", rel)
			}
		}

		if _, ok := f.ring.secrets[credentials.Service+"/gateway-qa"]; ok {
			t.Fatal("login mode stored a key")
		}

		// Re-running changes nothing; uninstalling restores everything and
		// removes the extension directories.
		snapshot := f.snapshot()

		if stdout, stderr, code = f.run("", "gateway", "install", "--yes", "--harness",
			"omp,claude-code,codex,opencode,pi"); code != 0 || !strings.Contains(stdout, "up to date") {
			t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
		}

		assertSame(t, snapshot, f.snapshot(), "re-install")

		if stdout, stderr, code = f.run("", "gateway", "uninstall", "--yes"); code != 0 {
			t.Fatalf("uninstall = %d, %q, %q", code, stdout, stderr)
		}

		after := f.snapshot()
		delete(after, ".config/hep/gateway/install.json")
		assertSame(t, before, after, "uninstall")

		for _, rel := range []string{
			".omp/agent/extensions", ".pi/agent/extensions", ".config/opencode/plugins",
		} {
			if f.exists(rel) {
				t.Fatalf("uninstall left %s", rel)
			}
		}
	}
}

// checkExtensions requires the hepos extension and its profile in omp, Pi
// and OpenCode.
func (f *fixture) checkExtensions() {
	t := f.t
	t.Helper()

	dirs := map[string]string{
		"omp":      ".omp/agent/extensions/hepos-gateway-hep-qa",
		"pi":       ".pi/agent/extensions/hepos-gateway-hep-qa",
		"opencode": ".config/opencode/plugins/hepos-gateway-hep-qa",
	}

	for id, dir := range dirs {
		modules, err := harness.Extension(id)
		if err != nil {
			t.Fatal(err)
		}

		for name, body := range modules {
			if f.read(dir+"/"+name) != string(body) {
				t.Fatalf("%s/%s is not the embedded module", dir, name)
			}
		}

		want := "{\n" +
			`  "harness": "` + id + "\",\n" +
			`  "provider": "hep-qa",` + "\n" +
			`  "name": "hepos Gateway (QA)",` + "\n" +
			`  "gateway": "` + f.gateway.URL + "\",\n" +
			`  "issuer": "` + f.gateway.URL + "\",\n" +
			`  "client_id": "hepg-` + id + "\",\n" +
			`  "status_file": "` + f.path(f.statusFile(id, dir)) + "\"\n" +
			"}\n"
		if got := f.read(dir + "/profile.json"); got != want {
			t.Fatalf("%s/profile.json:\n%s\nwant\n%s", dir, got, want)
		}
	}
}

func (f *fixture) checkClaudeLogin() {
	f.t.Helper()

	body := f.read(".claude/settings.json")
	for _, fragment := range []string{
		`"apiKeyHelper": "` + f.self + ` gateway token --harness claude-code --env qa --auth login"`,
		`"ANTHROPIC_BASE_URL": "` + f.gateway.URL + `"`,
		`"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1"`,
		`"CLAUDE_CODE_API_KEY_HELPER_TTL_MS": "600000"`,
		`"ANTHROPIC_CUSTOM_HEADERS": "X-Harness-ID: claude-code"`,
	} {
		if !strings.Contains(body, fragment) {
			f.t.Fatalf("Claude Code settings lack %q:\n%s", fragment, body)
		}
	}
}

// checkCodexLogin requires Codex's native sign-in (0.166 and later) or the
// auth.command through hep, the live catalog, and no fixed model; the
// install names the variant.
func (f *fixture) checkCodexLogin(native bool, stdout string) {
	t := f.t
	t.Helper()

	config := f.read(".codex/config.toml")
	want := []string{
		"# codex", "[mcp_servers.docs]", "[model_providers.hep-qa]", `wire_api = "responses"`,
		`base_url = "` + f.gateway.URL + `/v1"`,
		`model_catalog_url = "` + f.gateway.URL + `/v1/codex/models"`,
		"request_max_retries = 0", "stream_max_retries = 0",
	}
	unwanted := []string{"model_catalog_json", "credentials_store"}

	if native {
		want = append(want, "[model_providers.hep-qa.gateway_oauth]", `client_id = "hepg-codex"`,
			`authorization_url = "`+f.gateway.URL+`/oauth/authorize"`, `token_url = "`+f.gateway.URL+`/oauth/token"`,
			`resource = "hepg-data"`, `scopes = ["openid", "profile", "email"]`, "redirect_port = 43127")
		unwanted = append(unwanted, "[model_providers.hep-qa.auth]", "offline_access")

		if !strings.Contains(stdout, "Codex 0.172.0 signs in itself") {
			t.Fatalf("the install does not name Codex's sign-in:\n%s", stdout)
		}
	} else {
		want = append(want, "[model_providers.hep-qa.auth]", `command = "`+f.self+`"`,
			`args = ["gateway", "token", "--harness", "codex", "--env", "qa", "--auth", "login"]`, "timeout_ms = 60000")
		unwanted = append(unwanted, "gateway_oauth")

		if !strings.Contains(stdout, "Codex 0.164.0 signs in through hep") {
			t.Fatalf("the install does not name Codex's sign-in:\n%s", stdout)
		}
	}

	for _, fragment := range want {
		if !strings.Contains(config, fragment) {
			t.Fatalf("config.toml lacks %q:\n%s", fragment, config)
		}
	}

	for _, fragment := range unwanted {
		if strings.Contains(config, fragment) {
			t.Fatalf("config.toml has %q:\n%s", fragment, config)
		}
	}

	if profile := f.read(
		".codex/hep-qa.config.toml",
	); profile != "model_provider = \"hep-qa\"\nweb_search = \"disabled\"\n" {
		t.Fatalf("the Codex profile:\n%s", profile)
	}
}

// TestGatewayCodexProfileKeepsCodexSettings: Codex writes its own settings
// into the profile it runs; hep's values stay its only managed ones, so a
// re-install and the uninstall leave Codex's.
func TestGatewayCodexProfileKeepsCodexSettings(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"

	f.mustRun("", "gateway", "install", "--yes", "--harness", "codex")
	f.write(".codex/hep-qa.config.toml", f.read(".codex/hep-qa.config.toml")+
		"\n[tui]\nscreen_reader_detection_done = true\n")

	f.mustRun("", "gateway", "install", "--yes", "--harness", "codex")
	f.mustRun("", "gateway", "uninstall", "--yes")

	if got := strings.TrimSpace(
		f.read(".codex/hep-qa.config.toml"),
	); got != "[tui]\nscreen_reader_detection_done = true" {
		t.Fatalf("uninstall left the profile as:\n%q", got)
	}
}

// TestGatewayCodexFileStore: without an OS keyring, Codex keeps its own
// sign-in in a file only with --allow-file-storage.
func TestGatewayCodexFileStore(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"
	f.keyringDown = true

	_, stderr, code := f.run("", "gateway", "install", "--yes", "--harness", "codex")
	if code != 0 || !strings.Contains(stderr, "--allow-file-storage") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if strings.Contains(f.read(".codex/config.toml"), "credentials_store") {
		t.Fatal("Codex was told to keep its sign-in in a file without the opt-in")
	}

	f.mustRun("", "gateway", "install", "--yes", "--allow-file-storage", "--harness", "codex")

	if !strings.Contains(f.read(".codex/config.toml"), `credentials_store = "file"`) {
		t.Fatal("Codex keeps its sign-in in the unreachable keyring despite the opt-in")
	}
}

// TestGatewayLoginDeviceGrant: `hep gateway login` runs the device grant
// as hep-gateway, shows the code on stderr, and stores the session.
func TestGatewayLoginDeviceGrant(t *testing.T) {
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
		"client_id": "hep-gateway", "scope": "openid profile email", "resource": "hepg-data",
		"hep_device_name": "devbox",
	} {
		if form.Get(name) != want {
			t.Fatalf("device authorization %s = %q, want %q", name, form.Get(name), want)
		}
	}

	if f.issuer.polls.Load() != 3 {
		t.Fatalf("polled %d times", f.issuer.polls.Load())
	}

	session := f.session()
	if !strings.Contains(session, f.issuer.refreshToken()) || strings.Contains(stdout+stderr, "rt-") {
		t.Fatal("the session was not stored, or its token was printed")
	}

	// --json says the same, without tokens.
	stdout, _, code := f.run("", "gateway", "login", "--json")

	var report struct {
		Subject   string `json:"subject"`
		Email     string `json:"email"`
		Workspace string `json:"workspace"`
		Storage   string `json:"storage"`
	}

	if code != 0 || sonic.Unmarshal([]byte(stdout), &report) != nil || report.Subject != issuerSubject ||
		report.Workspace != issuerWorkspace || report.Storage != "keyring" || strings.Contains(stdout, "rt-") {
		t.Fatalf("login --json = %d, %q", code, stdout)
	}

	// The replaced sign-in is signed out.
	if f.issuer.revokes.Load() != 1 {
		t.Fatalf("the earlier sign-in was not revoked (%d)", f.issuer.revokes.Load())
	}
}

// TestGatewayLoginNeedsStorageFirst: without an OS keyring, login refuses
// before the person approves a sign-in hep could not keep; with
// --allow-file-storage it keeps it in a private file.
func TestGatewayLoginNeedsStorageFirst(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true

	_, stderr, code := f.run("", "gateway", "login")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "--allow-file-storage") ||
		f.issuer.deviceForm.Load() != nil {
		t.Fatalf("login without storage = %d, %q", code, stderr)
	}

	f.login("--allow-file-storage")

	stored := ".config/hep/credentials/gateway-qa-session.secret"

	info, err := os.Stat(f.path(stored))
	if err != nil || info.Mode().Perm() != 0o600 || !strings.Contains(f.read(stored), f.issuer.refreshToken()) {
		t.Fatalf("the sign-in is not in a private file: %v", err)
	}

	// The helper refreshes it in the file.
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")
	f.shift(14 * time.Minute)

	if token, _, code := f.run(
		"",
		"gateway",
		"token",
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

// TestGatewayLoginRefused: a refused or expired sign-in stores nothing.
func TestGatewayLoginRefused(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.deny.Store(true)

	_, stderr, code := f.run("", "gateway", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "refused") || f.session() != "" {
		t.Fatalf("refused login = %d, %q", code, stderr)
	}
}

// TestGatewayLoginRefusesForeignEndpoints: discovery naming an endpoint on
// another origin is refused before anything is posted.
func TestGatewayLoginRefusesForeignEndpoints(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.base = "https://evil.example"

	_, stderr, code := f.run("", "gateway", "login")
	if code == 0 || !strings.Contains(stderr, "another origin") || f.issuer.deviceForm.Load() != nil {
		t.Fatalf("login = %d, %q", code, stderr)
	}
}

// TestGatewayTokenInLoginMode: the helper of a login-mode install prints an
// access token, reusing it while more than 11 minutes remain and
// refreshing it (rotating the stored refresh token first) otherwise.
func TestGatewayTokenInLoginMode(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")

	first, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != 0 || !f.issuer.validAccess("Bearer "+first) || strings.Contains(first, "\n") {
		t.Fatalf("token = %d, %q", code, first)
	}

	// Three minutes later 12 remain, more than a helper caches it for: reuse.
	f.shift(3 * time.Minute)

	again, _, _ := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if again != first || f.issuer.refreshes.Load() != 0 {
		t.Fatal("a fresh access token was not reused")
	}

	// Five minutes later 10 remain: Claude Code and Codex would keep it for
	// 10 minutes more, past its expiry, so hep refreshes.
	f.shift(5 * time.Minute)

	old := f.issuer.refreshToken()

	if token, _, code := f.run(
		"",
		"gateway",
		"token",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code != 0 ||
		token == first ||
		f.issuer.refreshes.Load() != 1 {
		t.Fatalf("a token expiring within the helpers' cache time was handed out again (%d)", code)
	}

	if form := *f.issuer.refreshForm.Load(); form.Get("refresh_token") != old {
		t.Fatalf("refresh form = %v", form)
	}

	// 13 minutes later the refreshed token is short too: refresh.
	f.shift(13*time.Minute + 30*time.Second)

	old = f.issuer.refreshToken()

	refreshed, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != 0 || refreshed == first || !f.issuer.validAccess("Bearer "+refreshed) {
		t.Fatalf("refresh = %d", code)
	}

	form := *f.issuer.refreshForm.Load()
	if form.Get("client_id") != "hep-gateway" || form.Get("resource") != "hepg-data" ||
		form.Get("refresh_token") != old {
		t.Fatalf("refresh form = %v", form)
	}

	if !strings.Contains(f.session(), f.issuer.refreshToken()) || strings.Contains(f.session(), `"`+old+`"`) {
		t.Fatal("the rotated refresh token was not stored")
	}

	// A key-mode install of another harness still gets the key.
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	if key, _, _ := f.run("", "gateway", "token", "--harness", "omp"); key != testKey {
		t.Fatal("key mode no longer gets the key")
	}

	// A revoked sign-in is exit 5 with the way back.
	f.issuer.ended.Store(true)
	f.shift(time.Hour)

	_, stderr, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hep gateway login --env qa") {
		t.Fatalf("token after the sign-in ended = %d, %q", code, stderr)
	}
}

// TestGatewayTokenLoginNeverToTerminal keeps the terminal refusal in
// login mode.
func TestGatewayTokenLoginNeverToTerminal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "claude-code")
	f.terminal = true

	stdout, _, code := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	if code != int(exit.Blocked) || stdout != "" {
		t.Fatalf("token to a terminal = %d, %q", code, stdout)
	}
}

// TestGatewayInstallLoginWithoutSession: Claude Code needs hep's sign-in.
// Without a terminal hep installs and says how to sign in; in one it signs
// in first.
func TestGatewayInstallLoginWithoutSession(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run("", "gateway", "install", "--yes", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, "hep gateway login --env qa") || f.session() != "" {
		t.Fatalf("install without a terminal = %d, %q", code, stderr)
	}

	g := newFixture(t)
	g.terminal = true

	_, stderr, code = g.run("", "gateway", "install", "--yes", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, userCode) || g.session() == "" {
		t.Fatalf("install in a terminal = %d, %q", code, stderr)
	}

	// omp, Pi and OpenCode sign in themselves: no sign-in through hep.
	h := newFixture(t)
	h.terminal = true

	_, stderr, code = h.run("", "gateway", "install", "--yes", "--harness", "omp,pi,opencode")
	if code != 0 || strings.Contains(stderr, userCode) || h.issuer.deviceForm.Load() != nil {
		t.Fatalf("extension install = %d, %q", code, stderr)
	}

	if !strings.Contains(stderr+h.mustRun("", "gateway", "status"), "/login hep-qa") {
		t.Fatal("nothing says how to sign in in omp and Pi")
	}
}

// TestGatewayLogoutRevokes: logout revokes the refresh token at the issuer
// and deletes the session.
func TestGatewayLogoutRevokes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	token := f.issuer.refreshToken()

	stdout := f.mustRun("", "gateway", "logout")
	if f.session() != "" || !strings.Contains(stdout, "Signed out") {
		t.Fatalf("logout = %q", stdout)
	}

	form := *f.issuer.revokeForm.Load()
	if form.Get("token") != token || form.Get("client_id") != "hep-gateway" ||
		form.Get("token_type_hint") != "refresh_token" {
		t.Fatalf("revoke form = %v", form)
	}

	if stdout = f.mustRun("", "gateway", "logout"); !strings.Contains(stdout, "Not signed in") {
		t.Fatalf("second logout = %q", stdout)
	}
}

// TestGatewaySwitchAuthModes: re-installing in the other mode removes the
// first mode's managed values, and uninstalling restores the originals.
func TestGatewaySwitchAuthModes(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"

	for _, hc := range harnessCases {
		for rel, body := range hc.existing {
			f.write(rel, body)
		}
	}

	before := f.snapshot()
	all := []string{"--yes", "--harness", "omp,claude-code,codex,opencode,pi"}

	f.mustRun(testKey, append([]string{"gateway", "install", "--auth", "key", "--key-stdin", "--opencode-key-file"},
		all...)...)
	f.mustRun("", append([]string{"gateway", "install"}, all...)...)

	f.checkExtensions()
	f.checkCodexLogin(true, "Codex 0.172.0 signs in itself")

	for _, rel := range []string{".omp/agent/models.yml", ".pi/agent/models.json", ".config/opencode/opencode.json"} {
		if f.read(rel) != before[rel] {
			t.Fatalf("login mode kept key mode's values in %s:\n%s", rel, f.read(rel))
		}
	}

	for _, rel := range []string{".config/hep/credentials/opencode-hep-qa.key", ".codex/hep-qa.models.json"} {
		if f.exists(rel) {
			t.Fatalf("login mode kept %s", rel)
		}
	}

	f.mustRun("", append([]string{"gateway", "install", "--auth", "key", "--opencode-key-file"}, all...)...)

	for _, rel := range []string{
		".omp/agent/extensions", ".pi/agent/extensions", ".config/opencode/plugins",
	} {
		if f.exists(rel) {
			t.Fatalf("key mode kept %s", rel)
		}
	}

	if config := f.read(".codex/config.toml"); strings.Contains(config, "gateway_oauth") ||
		strings.Contains(config, "model_catalog_url") {
		t.Fatalf("key mode kept login mode's Codex values:\n%s", config)
	}

	f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	after := f.snapshot()
	delete(after, ".config/hep/gateway/install.json")
	assertSame(t, before, after, "uninstall")
}

// TestGatewayStatusLogin reports each harness's sign-in: hep's session with
// a live /v1/models check, the extension's status file, or Codex's own.
func TestGatewayStatusLogin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp,claude-code,codex,pi")

	f.write(f.statusFile("omp", ".omp/agent/extensions/hepos-gateway-hep-qa"), `{"version":1,"signed_in":true,`+
		`"subject":"user_02",`+
		`"workspace":"ws_02","client_id":"hepg-omp","session_expires_hint":null,`+
		`"access_expires_at":"2026-11-25T10:15:00Z","updated_at":"2026-11-25T10:00:00Z",`+
		`"models":{"ok":true,"count":2,"checked_at":"2026-11-25T10:00:00Z"}}`)

	stdout, stderr, code := f.run("", "gateway", "status", "--json")
	if code != 0 {
		t.Fatalf("status = %d, %q, %q", code, stdout, stderr)
	}

	var report struct {
		Session struct {
			Subject   string `json:"subject"`
			Email     string `json:"email"`
			Workspace string `json:"workspace"`
			Expires   string `json:"access_expires_at"`
			SignedIn  bool   `json:"signed_in"`
		} `json:"session"`
		Installs []struct {
			Harness string `json:"harness"`
			Auth    string `json:"auth"`
			SignIn  struct {
				By        string `json:"by"`
				Subject   string `json:"subject"`
				Workspace string `json:"workspace"`
				Expires   string `json:"access_expires_at"`
				Reported  string `json:"last_reported_at"`
				Models    *struct {
					Error string `json:"error"`
					Count int    `json:"count"`
					OK    bool   `json:"ok"`
					Live  bool   `json:"live"`
				} `json:"models"`
				SignedIn bool `json:"signed_in"`
			} `json:"sign_in"`
			Drift []string `json:"drift"`
		} `json:"installs"`
	}

	if err := sonic.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatal(err)
	}

	if !report.Session.SignedIn || report.Session.Email != issuerEmail || report.Session.Workspace != issuerWorkspace ||
		report.Session.Expires == "" {
		t.Fatalf("session = %+v", report.Session)
	}

	byID := map[string]int{}
	for i, entry := range report.Installs {
		byID[entry.Harness] = i

		if entry.Auth != "login" || len(entry.Drift) != 0 {
			t.Fatalf("%s: %+v", entry.Harness, entry)
		}
	}

	claude := report.Installs[byID["claude-code"]].SignIn
	if claude.By != "hep" || !claude.SignedIn || claude.Subject != issuerSubject || claude.Models == nil ||
		!claude.Models.Live || !claude.Models.OK || claude.Models.Count != 3 {
		t.Fatalf("claude-code sign-in = %+v", claude)
	}

	omp := report.Installs[byID["omp"]].SignIn
	if omp.By != "extension" || !omp.SignedIn || omp.Subject != "user_02" || omp.Workspace != "ws_02" ||
		omp.Expires != "2026-11-25T10:15:00Z" || omp.Models == nil || omp.Models.Live || omp.Models.Count != 2 ||
		omp.Reported != "2026-11-25T10:00:00Z" {
		t.Fatalf("omp sign-in = %+v", omp)
	}

	if pi := report.Installs[byID["pi"]].SignIn; pi.By != "extension" || pi.SignedIn {
		t.Fatalf("pi sign-in = %+v", pi)
	}

	if codex := report.Installs[byID["codex"]].SignIn; codex.By != "codex" || codex.Models != nil {
		t.Fatalf("codex sign-in = %+v", codex)
	}

	text := f.mustRun("", "gateway", "status")
	for _, fragment := range []string{
		issuerEmail, "workspace " + issuerWorkspace, "3 models", "managed by Codex", "/login hep-qa",
		// The extension's report may predate a sign-out inside the harness.
		"last reported by the extension at 2026-11-25T10:00:00Z: user_02",
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("status lacks %q:\n%s", fragment, text)
		}
	}

	if strings.Contains(stdout+text, "rt-") || strings.Contains(stdout+text, ".sig") {
		t.Fatal("status printed a token")
	}
}

// TestGatewayUninstallLogoutLogin: uninstall --logout removes the
// extensions, signs hep out once nothing needs its session, signs Pi out
// with its own command, and names what is left for the others.
func TestGatewayUninstallLogoutLogin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"
	f.login()
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp,claude-code,codex,opencode,pi")
	piStatus := f.statusFile("pi", ".pi/agent/extensions/hepos-gateway-hep-qa")
	f.write(piStatus, `{"version":1,"signed_in":true}`)
	f.write(".pi/agent/auth.json", `{"hep-qa":{"type":"oauth","access":"a","refresh":"rt-pi","expires":1},`+
		`"other":{"type":"api_key","key":"k"}}`)

	// Claude Code still needs hep's sign-in: it stays. Pi's own refresh
	// token is revoked as hepg-pi, then Pi removes it.
	stdout := f.mustRun("", "gateway", "uninstall", "--yes", "--logout", "--harness", "pi")
	if f.session() == "" || f.issuer.revokes.Load() != 1 || !strings.Contains(stdout, "Claude Code") ||
		strings.Contains(stdout, "rt-pi") {
		t.Fatalf("partial uninstall --logout = %q", stdout)
	}

	if form := f.issuer.revokeForm.Load(); form.Get("client_id") != "hepg-pi" || form.Get("token") != "rt-pi" {
		t.Fatalf("Pi's sign-in was revoked as %v", form)
	}

	if !f.ranMatching("PI_CODING_AGENT_DIR="+f.path(".pi/agent")+" ", "auth logout hep-qa") || f.exists(piStatus) {
		t.Fatalf("Pi was not signed out: %q", *f.ran)
	}

	token := f.issuer.refreshToken()
	f.openCodeAuth = `[{"id":"hep-qa","connections":[{"type":"credential","id":"cred_1","label":"hepos Gateway (QA)"}]}]`
	stdout = f.mustRun("", "gateway", "uninstall", "--yes", "--logout")

	if f.session() != "" || f.issuer.revokes.Load() != 2 || f.issuer.revokeForm.Load().Get("token") != token {
		t.Fatal("hep's sign-in was not revoked and deleted")
	}

	// OpenCode signed out through its plugin before it went.
	if !f.ranMatching("opencode auth logout --standalone hep-qa cred_1") {
		t.Fatalf("OpenCode was not signed out: %q", *f.ran)
	}

	for _, fragment := range []string{"/logout hep-qa", "OpenCode     local sign-in removed", "Codex", "stays valid"} {
		if !strings.Contains(stdout, fragment) {
			t.Fatalf("uninstall --logout does not name %q:\n%s", fragment, stdout)
		}
	}

	for _, rel := range []string{".omp/agent/extensions", ".config/opencode/plugins", ".pi/agent/extensions"} {
		if f.exists(rel) {
			t.Fatalf("uninstall left %s", rel)
		}
	}
}

// TestGatewayExtensionsWithoutKeyring: on a machine without an OS keyring,
// installs that need no hep sign-in show no keyring error in status, and
// uninstall --logout still removes them and signs Pi out.
func TestGatewayExtensionsWithoutKeyring(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.keyringDown = true
	f.mustRun("", "gateway", "install", "--yes", "--harness", "omp,pi")

	if text := f.mustRun("", "gateway", "status"); strings.Contains(text, "credential store") {
		t.Fatalf("status reports a keyring no install needs:\n%s", text)
	}

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--yes", "--logout")
	if code != 0 || !f.ranMatching("auth logout hep-qa") || f.exists(".pi/agent/extensions") {
		t.Fatalf("uninstall --logout = %d, %q, %q, ran %q", code, stdout, stderr, *f.ran)
	}
}

// TestGatewayLoginConfigsHoldNoToken signs in, installs every harness in
// login mode, uses the helper, and greps every file outside the credential
// store for the tokens.
func TestGatewayLoginConfigsHoldNoToken(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()

	for _, args := range [][]string{
		{"gateway", "install", "--yes", "--harness", "omp,claude-code,codex,opencode,pi"},
		{"gateway", "status"},
		{"gateway", "status", "--json"},
	} {
		stdout, stderr, code := f.run("", args...)
		if code != 0 || strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
			t.Fatalf("%q = %d, %q, %q", args, code, stdout, stderr)
		}
	}

	access, _, _ := f.run("", "gateway", "token", "--harness", "claude-code", "--auth", "login")
	refresh := f.issuer.refreshToken()

	if access == "" {
		t.Fatal("no access token")
	}

	for rel, body := range f.snapshot() {
		if strings.Contains(body, access) || strings.Contains(body, refresh) {
			t.Fatalf("%s holds a token", rel)
		}
	}

	if entries, err := os.ReadDir(f.path(".config/hep/credentials")); err == nil && len(entries) > 0 {
		t.Fatalf("hep wrote credential files with an OS keyring: %v", entries)
	}

	if _, err := os.Stat(filepath.Join(f.home, ".config/hep/gateway/session-qa.lock")); err != nil {
		t.Fatal("the session lock was not used")
	}
}

// TestGatewayCodexProfileFileMigrates: an install from before hep managed
// the Codex profile's keys owned the whole file; a re-install takes over its
// keys without a conflict, and uninstall still removes the file.
func TestGatewayCodexProfileFileMigrates(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.mustRun(testKey, "gateway", "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "codex")

	profile := ".codex/hep-qa.config.toml"
	legacy := "# Written by `hep gateway install`; `codex --profile hep-qa` selects hepos Gateway (QA).\n" +
		"model_provider = \"hep-qa\"\nmodel = \"claude-opus-5.5\"\nmodel_catalog_json = \"" +
		f.path(".codex/hep-qa.models.json") + "\"\nweb_search = \"disabled\"\n"
	f.write(profile, legacy)

	f.editManifest(func(manifest *gateway.Manifest) {
		record := manifest.Installs["qa/codex"].Files[f.path(profile)]
		record.Values = []gateway.ValueRecord{{Kind: gateway.KindFile, Hash: sha(legacy)}}
		record.Written = sha(legacy)
	})

	f.mustRun("", "gateway", "install", "--auth", "key", "--yes", "--harness", "codex")

	if got := f.read(
		profile,
	); strings.Contains(got, "# Written") ||
		!strings.Contains(got, `model = "claude-opus-5.5"`) {
		t.Fatalf("the re-install left the profile as:\n%s", got)
	}

	f.mustRun("", "gateway", "uninstall", "--yes")

	if f.exists(profile) {
		t.Fatal("uninstall left the profile")
	}
}
