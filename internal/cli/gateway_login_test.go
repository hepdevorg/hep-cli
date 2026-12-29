package cli_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/harness"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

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

		stdout, stderr, code := f.run("", "install", "--json", "--yes", "--no-plugin", "--harness",
			"omp,claude-code,codex,opencode,pi")
		if code != 0 {
			t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
		}

		f.checkExtensions()
		f.checkClaudeLogin()
		f.checkCodexLogin(codex == "codex-cli 0.172.0", "model = \"claude-opus-5.5\"\n", stdout)

		// Nothing of key mode: no key stored, no provider in the key-mode
		// files, no key file, no Codex catalog.
		for rel, body := range before {
			if rel == ".claude/settings.json" || rel == ".codex/config.toml" {
				continue
			}

			if rel == ompModels {
				body = withIcon(body)
			}

			if got := f.read(rel); got != body {
				t.Fatalf("login mode changed %s:\n%s", rel, got)
			}
		}

		for _, rel := range []string{
			".config/hep/credentials/opencode-hep-qa-infra.key", ".codex/hep-qa-infra.models.json",
		} {
			if f.exists(rel) {
				t.Fatalf("login mode wrote %s", rel)
			}
		}

		if _, ok := f.ring.secrets[credentials.Service+"/gateway-qa.hep.dev"]; ok {
			t.Fatal("login mode stored a key")
		}

		// Re-running changes nothing; uninstalling restores everything and
		// removes the extension directories.
		snapshot := f.snapshot()

		if stdout, stderr, code = f.run("", "install", "--no-plugin", "--harness",
			"omp,claude-code,codex,opencode,pi"); code != 0 || !strings.Contains(stdout, "up to date") {
			t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
		}

		assertSame(t, snapshot, f.snapshot(), "re-install")

		if stdout, stderr, code = f.run("", "uninstall", "--yes"); code != 0 {
			t.Fatalf("uninstall = %d, %q, %q", code, stdout, stderr)
		}

		after := f.snapshot()
		delete(after, ".config/hep/gateway/install.json")
		// hep's sign-in stays (no --logout), and with it the non-secret marker that it is
		// in the OS credential store.
		delete(after, ".local/state/hep/session/credentials/session-qa.hep.dev.keyring")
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
		"omp":      ".omp/agent/extensions/hepos-gateway-hep-qa-infra",
		"pi":       ".pi/agent/extensions/hepos-gateway-hep-qa-infra",
		"opencode": ".config/opencode/plugins/hepos-gateway-hep-qa-infra",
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
			`  "provider": "hep-qa-infra",` + "\n" +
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
		`"apiKeyHelper": "` + f.self + ` gateway token --harness claude-code --env qa --auth login --realm qa.hep.dev"`,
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
// auth.command through hep, the live catalog, and a profile that sets model,
// when hep could read it; the install names the variant.
func (f *fixture) checkCodexLogin(native bool, model, stdout string) {
	t := f.t
	t.Helper()

	config := f.read(".codex/config.toml")
	want := []string{
		"# codex", "[mcp_servers.docs]", "[model_providers.hep-qa-infra]", `wire_api = "responses"`,
		`base_url = "` + f.gateway.URL + `/v1"`,
		`model_catalog_url = "` + f.gateway.URL + `/v1/codex/models"`,
		"request_max_retries = 0", "stream_max_retries = 0",
	}
	unwanted := []string{"model_catalog_json", "credentials_store"}

	if native {
		want = append(want, "[model_providers.hep-qa-infra.gateway_oauth]", `client_id = "hepg-codex"`,
			`authorization_url = "`+f.gateway.URL+`/oauth/authorize"`, `token_url = "`+f.gateway.URL+`/oauth/token"`,
			`resource = "hepg-data"`, `scopes = ["openid", "profile", "email"]`, "redirect_port = 43127")
		unwanted = append(unwanted, "[model_providers.hep-qa-infra.auth]", "offline_access")

		if !strings.Contains(stdout, "Codex 0.172.0 signs in itself") {
			t.Fatalf("the install does not name Codex's sign-in:\n%s", stdout)
		}
	} else {
		want = append(
			want,
			"[model_providers.hep-qa-infra.auth]",
			`command = "`+f.self+`"`,
			`args = ["gateway", "token", "--harness", "codex", "--env", "qa", "--auth", "login", "--realm", "qa.hep.dev"]`,
			"timeout_ms = 60000",
		)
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
		".codex/hep-qa-infra.config.toml",
	); profile != "model_provider = \"hep-qa-infra\"\nweb_search = \"disabled\"\n"+model {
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

	f.mustRun("", "install", "--yes", "--harness", "codex")
	f.write(".codex/hep-qa-infra.config.toml", f.read(".codex/hep-qa-infra.config.toml")+
		"\n[tui]\nscreen_reader_detection_done = true\n")

	f.mustRun("", "install", "--yes", "--harness", "codex")
	f.mustRun("", "uninstall", "--yes")

	if got := strings.TrimSpace(
		f.read(".codex/hep-qa-infra.config.toml"),
	); got != "[tui]\nscreen_reader_detection_done = true" {
		t.Fatalf("uninstall left the profile as:\n%q", got)
	}
}

// TestGatewayCodexFileStore: without an OS keyring, Codex keeps its own
// sign-in in a private file, and the install says so on stderr.
func TestGatewayCodexFileStore(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"

	// The credential store goes away after a first install.
	if _, stderr, code := f.run("", "install", "--yes", "--harness", "codex"); code != 0 ||
		strings.Contains(stderr, "credential store") {
		t.Fatalf("install with a store = %d, %q", code, stderr)
	}

	f.keyringDown = true

	_, stderr, code := f.run("", "install", "--yes", "--harness", "codex")
	if code != 0 || !strings.Contains(stderr, "hep: the OS credential store is unavailable; Codex keeps its "+
		"hepos sign-in in $CODEX_HOME/secrets/gateway_oauth.json (mode 0600)") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if !strings.Contains(f.read(".codex/config.toml"), `credentials_store = "file"`) {
		t.Fatal("Codex keeps its sign-in in the unreachable keyring")
	}

	// The next install does not repeat it; status has it.
	if _, stderr, code = f.run("", "install", "--yes", "--harness", "codex"); code != 0 ||
		strings.Contains(stderr, "credential store") {
		t.Errorf("a second install = %d, %q", code, stderr)
	}

	if status := f.mustRun("", "status"); !strings.Contains(status, "secrets/gateway_oauth.json (mode 0600)") {
		t.Errorf("status:\n%s", status)
	}
}

func TestNativeProviderToken(t *testing.T) {
	t.Parallel()

	for _, id := range []string{"hermes", "openclaw"} {
		t.Run(id, func(t *testing.T) {
			f := newFixture(t)
			f.login()

			args := []string{"gateway", "token", "--env", "qa", "--harness", id, "--auth", "login"}

			out, _, code := f.run("", append(args, "--realm=qa.hep.dev")...)
			if code != 0 || !f.issuer.validAccess("Bearer "+out, gatewayAudience) {
				t.Fatalf("expected a Gateway access token, exit %d", code)
			}

			for _, invalid := range [][]string{
				args,
				append(args, "--realm=prod"),
				{"gateway", "token", "--harness", id, "--auth", "login", "--realm=prod"},
				{"gateway", "token", "--env", "qa", "--harness", id, "--realm=qa.hep.dev"},
				{"install", "--env", "qa", "--harness", id, "--yes"},
			} {
				if out, _, code := f.run("", invalid...); code == 0 || out != "" {
					t.Fatalf("unsafe helper or unsupported installer: %v, exit %d", invalid, code)
				}
			}

			f.terminal = true

			if out, _, code := f.run(
				"",
				append(args, "--realm=qa.hep.dev")...); code != int(exit.Blocked) ||
				out != "" {
				t.Fatal("did not refuse a terminal")
			}
		})
	}
}

// TestGatewayTokenInLoginMode: the helper of a login-mode install prints an
// access token, reusing it while more than 11 minutes remain and
// refreshing it (rotating the stored refresh token first) otherwise.
func TestGatewayTokenInLoginMode(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")

	first, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	if code != 0 || !f.issuer.validAccess("Bearer "+first, gatewayAudience) || strings.Contains(first, "\n") {
		t.Fatalf("token = %d, %q", code, first)
	}

	// Three minutes later 12 remain, more than a helper caches it for: reuse.
	f.shift(3 * time.Minute)

	refreshes := f.issuer.refreshes.Load()

	again, _, _ := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	if again != first || f.issuer.refreshes.Load() != refreshes {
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
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	); code != 0 ||
		token == first ||
		f.issuer.refreshes.Load() != refreshes+1 {
		t.Fatalf("a token expiring within the helpers' cache time was handed out again (%d)", code)
	}

	if form := *f.issuer.refreshForm.Load(); form.Get("refresh_token") != old {
		t.Fatalf("refresh form = %v", form)
	}

	// 13 minutes later the refreshed token is short too: refresh.
	f.shift(13*time.Minute + 30*time.Second)

	old = f.issuer.refreshToken()

	refreshed, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	if code != 0 || refreshed == first || !f.issuer.validAccess("Bearer "+refreshed, gatewayAudience) {
		t.Fatalf("refresh = %d", code)
	}

	form := *f.issuer.refreshForm.Load()
	if form.Get("client_id") != "hep" || form.Get("resource") != "hepg-data" ||
		form.Get("refresh_token") != old {
		t.Fatalf("refresh form = %v", form)
	}

	if !strings.Contains(f.session(), f.issuer.refreshToken()) || strings.Contains(f.session(), `"`+old+`"`) {
		t.Fatal("the rotated refresh token was not stored")
	}

	// A key-mode install of another harness still gets the key.
	f.mustRun(testKey, "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")

	if key, _, _ := f.run("", "gateway", "token", "--realm=qa.hep.dev", "--harness", "omp"); key != testKey {
		t.Fatal("key mode no longer gets the key")
	}

	// A revoked sign-in is exit 5 with the way back.
	f.issuer.ended.Store(true)
	f.shift(time.Hour)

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
	if code != int(exit.Auth) || !strings.Contains(stderr, "hep login --env qa") || f.session() != "" {
		t.Fatalf("token after the sign-in ended = %d, %q", code, stderr)
	}
}

// TestGatewayTokenLoginNeverToTerminal keeps the terminal refusal in
// login mode.
func TestGatewayTokenLoginNeverToTerminal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "claude-code")
	f.terminal = true

	stdout, _, code := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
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

	_, stderr, code := f.run("", "install", "--yes", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, "hep login --env qa") || f.session() != "" {
		t.Fatalf("install without a terminal = %d, %q", code, stderr)
	}

	g := newFixture(t)
	g.terminal = true

	_, stderr, code = g.run("", "install", "--yes", "--harness", "claude-code")
	if code != 0 || !strings.Contains(stderr, userCode) || g.session() == "" {
		t.Fatalf("install in a terminal = %d, %q", code, stderr)
	}

	// omp, Pi and OpenCode sign in themselves: no sign-in through hep.
	h := newFixture(t)
	h.terminal = true

	_, stderr, code = h.run("", "install", "--yes", "--harness", "omp,pi,opencode")
	if code != 0 || strings.Contains(stderr, userCode) || h.issuer.deviceForm.Load() != nil {
		t.Fatalf("extension install = %d, %q", code, stderr)
	}

	if !strings.Contains(stderr+h.mustRun("", "status"), "/login hep-qa-infra") {
		t.Fatal("nothing says how to sign in in omp and Pi")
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

	f.mustRun(testKey, append([]string{"install", "--no-plugin", "--auth", "key", "--key-stdin", "--opencode-key-file"},
		all...)...)
	f.mustRun("", append([]string{"install", "--no-plugin", "--auth", "login"}, all...)...)

	f.checkExtensions()
	f.checkCodexLogin(true, "", "Codex 0.172.0 signs in itself")

	for _, rel := range []string{".omp/agent/models.yml", ".pi/agent/models.json", ".config/opencode/opencode.json"} {
		want := before[rel]
		if rel == ompModels {
			want = withIcon(want)
		}

		if f.read(rel) != want {
			t.Fatalf("login mode kept key mode's values in %s:\n%s", rel, f.read(rel))
		}
	}

	for _, rel := range []string{".config/hep/credentials/opencode-hep-qa-infra.key", ".codex/hep-qa-infra.models.json"} {
		if f.exists(rel) {
			t.Fatalf("login mode kept %s", rel)
		}
	}

	f.mustRun("", append([]string{"install", "--auth", "key", "--opencode-key-file"}, all...)...)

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

	f.mustRun("", "uninstall", "--yes", "--logout")

	after := f.snapshot()
	delete(after, ".config/hep/gateway/install.json")
	assertSame(t, before, after, "uninstall")
}

// gatewayStatus is the hepos Gateway's part of `hep status --json`.
type gatewayStatus struct {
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
		Drift    []string `json:"drift"`
		Outdated bool     `json:"outdated"`
	} `json:"installs"`
}

// TestGatewayStatusLogin reports each harness's sign-in: hep's session with
// a live /v1/models check, the extension's status file, or Codex's own.
func TestGatewayStatusLogin(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "omp,claude-code,codex,pi")

	f.write(f.statusFile("omp", ".omp/agent/extensions/hepos-gateway-hep-qa-infra"), `{"version":1,"signed_in":true,`+
		`"subject":"user_02",`+
		`"workspace":"ws_02","client_id":"hepg-omp","session_expires_hint":null,`+
		`"access_expires_at":"2026-11-25T10:15:00Z","updated_at":"2026-11-25T10:00:00Z",`+
		`"models":{"ok":true,"count":2,"checked_at":"2026-11-25T10:00:00Z"}}`)

	stdout, stderr, code := f.run("", "status", "--json")
	if code != 0 {
		t.Fatalf("status = %d, %q, %q", code, stdout, stderr)
	}

	var status struct {
		Gateway gatewayStatus `json:"gateway"`
	}

	if err := sonic.Unmarshal([]byte(stdout), &status); err != nil {
		t.Fatal(err)
	}

	report := status.Gateway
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

	text := f.mustRun("", "status")
	for _, fragment := range []string{
		issuerEmail, "workspace Acme QA (" + issuerWorkspace + ")", "3 models", "managed by Codex", "/login hep-qa-infra",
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
	f.mustRun("", "install", "--yes", "--harness", "omp,claude-code,codex,opencode,pi")
	piStatus := f.statusFile("pi", ".pi/agent/extensions/hepos-gateway-hep-qa-infra")
	f.write(piStatus, `{"version":1,"signed_in":true}`)
	f.write(".pi/agent/auth.json", `{"hep-qa-infra":{"type":"oauth","access":"a","refresh":"rt-pi","expires":1},`+
		`"other":{"type":"api_key","key":"k"}}`)

	// Claude Code still needs hep's sign-in: it stays. Pi's own refresh
	// token is revoked as hepg-pi, then Pi removes it.
	stdout := f.mustRun("", "uninstall", "--yes", "--logout", "--harness", "pi")
	if f.session() == "" || f.issuer.revokes.Load() != 1 || !strings.Contains(stdout, "Claude Code") ||
		strings.Contains(stdout, "rt-pi") {
		t.Fatalf("partial uninstall --logout = %q", stdout)
	}

	if form := f.issuer.revokeForm.Load(); form.Get("client_id") != "hepg-pi" || form.Get("token") != "rt-pi" {
		t.Fatalf("Pi's sign-in was revoked as %v", form)
	}

	if !f.ranMatching("PI_CODING_AGENT_DIR="+f.path(".pi/agent")+" ", "auth logout hep-qa-infra") ||
		f.exists(piStatus) {
		t.Fatalf("Pi was not signed out: %q", *f.ran)
	}

	// omp's extension reports its sign-in; of Codex's hep sees only the file.
	f.write(f.statusFile("omp", ".omp/agent/extensions/hepos-gateway-hep-qa-infra"), `{"version":1,"signed_in":true}`)
	f.write(".codex/secrets/gateway_oauth.age", "encrypted")

	token := f.issuer.refreshToken()
	f.openCodeAuth = `[{"id":"hep-qa-infra","connections":[{"type":"credential","id":"cred_1","label":"hepos Gateway (QA)"}]}]`
	stdout = f.mustRun("", "uninstall", "--yes", "--logout")

	if f.session() != "" || f.issuer.revokes.Load() != 2 || f.issuer.revokeForm.Load().Get("token") != token {
		t.Fatal("hep's sign-in was not revoked and deleted")
	}

	// OpenCode signed out through its plugin before it went.
	if !f.ranMatching("opencode auth logout --standalone hep-qa-infra cred_1") {
		t.Fatalf("OpenCode was not signed out: %q", *f.ran)
	}

	for _, fragment := range []string{
		"omp          still signed in; run `omp auth-broker logout hep-qa-infra`", "OpenCode     local sign-in removed",
		"Codex        may still be signed in", "stays valid",
	} {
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
	f.mustRun("", "install", "--yes", "--harness", "omp,pi")

	if text := f.mustRun("", "status"); strings.Contains(text, "credential store") {
		t.Fatalf("status reports a keyring no install needs:\n%s", text)
	}

	stdout, stderr, code := f.run("", "uninstall", "--yes", "--logout")
	if code != 0 || !f.ranMatching("auth logout hep-qa-infra") || f.exists(".pi/agent/extensions") {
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
		{"install", "--yes", "--harness", "omp,claude-code,codex,opencode,pi"},
		{"status"},
		{"status", "--json"},
	} {
		stdout, stderr, code := f.run("", args...)
		if code != 0 || strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
			t.Fatalf("%q = %d, %q, %q", args, code, stdout, stderr)
		}
	}

	access, _, _ := f.run(
		"",
		"gateway",
		"token",
		"--realm=qa.hep.dev",
		"--harness",
		"claude-code",
		"--auth",
		"login",
	)
	refresh := f.issuer.refreshToken()

	if access == "" {
		t.Fatal("no access token")
	}

	for rel, body := range f.snapshot() {
		if strings.Contains(body, access) || strings.Contains(body, refresh) {
			t.Fatalf("%s holds a token", rel)
		}
	}

	// Only the non-secret marker that the sign-in is in the OS credential store.
	if entries, err := os.ReadDir(f.path(".local/state/hep/session/credentials")); err != nil || len(entries) != 1 ||
		entries[0].Name() != "session-qa.hep.dev.keyring" || f.read(".local/state/hep/session/credentials/session-qa.hep.dev.keyring") != "" {
		t.Fatalf("hep wrote credential files with an OS keyring: %v", entries)
	}

	if _, err := os.Stat(f.path(".local/state/hep/session/gateway/session-qa.hep.dev.lock")); err != nil {
		t.Fatal("the session lock was not used")
	}
}
