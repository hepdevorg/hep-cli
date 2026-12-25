package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

type doctorRow struct {
	ID        string `json:"id"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
	Source    string `json:"source"`
	Action    string `json:"action"`
	Age       *int64 `json:"age_seconds"`
	Workspace string `json:"workspace_id"`
}

func doctorRows(t *testing.T, out, harness, environment, profile string) map[string]doctorRow {
	t.Helper()

	var report struct {
		Version  int         `json:"schema_version"`
		Harness  string      `json:"harness"`
		Env      string      `json:"environment"`
		Profile  string      `json:"profile"`
		Observed time.Time   `json:"observed_at"`
		Checks   []doctorRow `json:"checks"`
	}
	if err := sonic.UnmarshalString(out, &report); err != nil || report.Version != 1 || report.Harness != harness ||
		report.Env != environment || report.Profile != profile || report.Observed.IsZero() {
		t.Fatalf("wrong report scope or shape: %v, %s", err, out)
	}

	rows := make(map[string]doctorRow, len(report.Checks))
	for _, row := range report.Checks {
		if row.ID == "" || row.Source == "" || row.State == "" || row.Reason == "" || rows[row.ID].ID != "" {
			t.Fatalf("incomplete or repeated check: %+v", row)
		}

		rows[row.ID] = row
	}

	return rows
}

func TestDoctorOfflineWithoutConfig(t *testing.T) {
	for _, harness := range []string{
		"omp", "pi", "opencode", "claude-code", "codex", "copilot", "grok", "cursor", "kiro", "antigravity",
		"hermes", "openclaw",
	} {
		t.Run(harness, func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			home := t.TempDir()
			env := &cli.Env{
				Source: config.Source{"HOME": home, "OMP_PROFILE": "work"}, AccountHome: home,
				Stdout: &stdout, Stderr: &stderr, Keyring: memRing{},
			}

			args := []string{"doctor", "--harness", harness, "--env", "prod", "--json"}
			if code := cli.Execute(t.Context(), env, args); code != 0 || stderr.Len() != 0 {
				t.Fatalf("doctor exit %d, stderr %s", code, stderr.String())
			}

			profile := ""
			if harness == "omp" {
				profile = "work"
			}

			rows := doctorRows(t, stdout.String(), harness, "prod", profile)
			if row := rows["cli.session"]; row.State != "failed" || row.Reason != "signed_out" ||
				row.Action != "login" {
				t.Fatalf("missing login guidance: %+v", row)
			}

			if rows["hepm.workspace"].State != "unavailable" || strings.Contains(stdout.String(), `"workspace_id"`) {
				t.Fatal("offline evidence implied a workspace")
			}

			switch harness {
			case "hermes", "openclaw":
				for _, id := range []string{"gateway.config", "gateway.session", "gateway.selection", "hepm.stdio"} {
					if rows[id].Reason != "requires_running_harness" {
						t.Fatalf("%s: cannot infer a plugin-owned connection from the CLI", id)
					}
				}

				if rows["registry.installs"].Reason != "empty" {
					t.Fatal("Registry skills install into it")
				}
			case "cursor":
				if rows["gateway.config"].State != "not_applicable" || rows["registry.installs"].Reason != "empty" {
					t.Fatal("Cursor CLI takes Registry skills but no Gateway install")
				}
			case "grok":
				for _, id := range []string{"gateway.config", "gateway.session", "gateway.selection"} {
					if row := rows[id]; row.State != "not_applicable" || row.Reason != "models_later" ||
						row.Action != "" {
						t.Fatalf("hepos models that come later look like a fault: %+v", row)
					}
				}

				if rows["registry.installs"].Reason != "empty" {
					t.Fatal("Registry skills install into it")
				}
			case "kiro", "antigravity":
				if rows["gateway.config"].State != "not_applicable" ||
					rows["registry.installs"].State != "not_applicable" {
					t.Fatal("offered an unsupported installer")
				}
			default:
				if rows["gateway.config"].Reason != "not_installed" || rows["registry.installs"].Reason != "empty" ||
					rows["registry.installs"].State != "ok" {
					t.Fatal("expected missing configuration and a valid empty Registry selection")
				}
			}

			if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
				t.Fatalf("doctor wrote to the empty home: %v %v", files, err)
			}
		})
	}
}

func TestDoctorRefusesAmbiguousScopeWithoutEcho(t *testing.T) {
	for _, flags := range [][]string{
		{"--harness", "omp"},
		{"--env", "prod"},
		{"--env", "prod", "--harness", testKey},
		{"--env", testKey, "--harness", "omp"},
		{"--env", "qa", "--harness", "omp", "--omp-profile", testKey},
		{"--env", "prod", "--harness", "pi", "--omp-profile", "work"},
		{"--env", "qa", "--harness", "omp", "--omp-profile", "all"},
		{"--env", "qa", "--harness", "omp", "--omp-profile", "a", "--omp-profile", "b"},
	} {
		out, stderr, code := run(t, append([]string{"doctor", "--json"}, flags...)...)
		if code != int(exit.Usage) || out != "" || strings.Contains(stderr, testKey) {
			t.Fatal("invalid scope accepted or error leaked an argument")
		}
	}
}

func TestDoctorHistoricalReportIsNotLive(t *testing.T) {
	f := newFixture(t)
	f.write(".omp/profiles/work/agent/settings.yml", "")
	f.mustRun("", "install", "--yes", "--harness", "omp", "--omp-profile", "work")

	f.now = func() time.Time { return time.Date(2026, 12, 20, 20, 0, 0, 0, time.UTC) }
	status := f.statusFile("omp", ".omp/profiles/work/agent/extensions/hepos-gateway-hep-qa-infra")
	f.write(status, `{"version":1,"signed_in":true,"subject":"`+testKey+`","workspace":"`+betaWorkspace+`",`+
		`"client_id":"hepg-omp","updated_at":"2026-12-20T18:00:00Z","models":{"ok":true,"count":2,`+
		`"workspace_id":"`+acmeWorkspace+`","error":"https://private.invalid/?code=SENSITIVE",`+
		`"checked_at":"2026-12-20T17:00:00Z"}}`)
	f.write("project/.git/HEAD", "ref: refs/heads/main")
	f.write("project/.brain.yaml", "version: 1\nproject: sensitive-project\n")
	f.write("project/AGENTS.md", "<!-- hep-brain:begin etag=v1 -->\n<!-- hep-brain:agents AGENTS.md -->\n"+
		"SENSITIVE\n<!-- hep-brain:end -->\n")

	before := f.snapshot()
	requests := f.requests.Load()

	args := []string{"doctor", "--harness", "omp", "--env", "qa", "--omp-profile", "work"}
	for _, json := range []bool{true, false} {
		flags := args
		if json {
			flags = append(flags, "--json")
		}

		out, stderr, code := f.run("", flags...)
		if code != 0 || stderr != "" || strings.Contains(out, testKey) || strings.Contains(out, betaWorkspace) ||
			strings.Contains(strings.ToLower(out), "sensitive") || strings.Contains(out, "\x1b") {
			t.Fatal("doctor failed or exposed untrusted report or checkout content")
		}

		if !json {
			for _, want := range []string{"omp / qa / profile work", "gateway.catalog", "reported models listed", "stale", "10800s ago", acmeWorkspace} {
				if !strings.Contains(out, want) {
					t.Fatalf("human report missing %q", want)
				}
			}

			continue
		}

		rows := doctorRows(t, out, "omp", "qa", "work")
		if rows["brain.render"].Reason != "managed_block_present" {
			t.Fatal("did not distinguish rendered guidance from live loading")
		}

		if rows["gateway.config"].Reason != "configured" || rows["gateway.selection"].State != "unavailable" ||
			rows["gateway.turn"].State != "skipped" || rows["brain.config"].State != "ok" || rows["brain.loaded"].State != "unavailable" {
			t.Fatalf("configuration was confused with running selection or a verified turn: %+v", rows)
		}

		if row := rows["gateway.workspace"]; row.State != "stale" || row.Source != "extension_report" ||
			row.Workspace != acmeWorkspace || row.Age == nil || *row.Age != 10800 || rows["gateway.comparison"].State != "unknown" {
			t.Fatalf("wrong workspace evidence: %+v", row)
		}
	}

	assertSame(t, before, f.snapshot(), "doctor")

	if f.requests.Load() != requests {
		t.Fatal("local doctor contacted Gateway")
	}

	other := f.mustRun("", "doctor", "--env", "qa", "--harness", "omp", "--json")
	if doctorRows(t, other, "omp", "qa", "default")["gateway.config"].Reason != "not_installed" ||
		strings.Contains(other, acmeWorkspace) {
		t.Fatal("another profile's installation leaked into default")
	}

	f.env = config.Source{"PI_CONFIG_DIR": ".other"}

	moved := f.mustRun("", append(args, "--json")...)
	if doctorRows(t, moved, "omp", "qa", "work")["gateway.config"].Reason != "different_config_root" ||
		strings.Contains(moved, acmeWorkspace) {
		t.Fatal("another config root's report was accepted")
	}
}

func TestDoctorHarnessProbeDoesNotBorrowCLISession(t *testing.T) {
	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--harness", "pi", "--yes")
	f.write(f.statusFile("pi", ".pi/agent/extensions/hepos-gateway-hep-qa-infra"),
		`{"version":1,"client_id":"hepg-pi","updated_at":"2026-12-01T12:00:00Z","signed_in":true,"models":null}`)

	requests, refreshes := f.requests.Load(), f.issuer.refreshes.Load()
	f.accounts.directory.Store(new(strings.Replace(workspacesJSON, meProducts(true), meProducts(false), 1)))

	out := f.mustRun("", "doctor", "--harness", "pi", "--env", "qa", "--probe", "--json")

	rows := doctorRows(t, out, "pi", "qa", "")
	if rows["cli.workspace"].Workspace != acmeWorkspace || rows["cli.product.gateway"].Reason != "product_disabled" ||
		rows["gateway.catalog"].State != "pending" || rows["gateway.workspace"].Workspace != "" ||
		rows["gateway.comparison"].State != "unknown" || f.requests.Load() != requests || f.issuer.refreshes.Load() != refreshes {
		t.Fatalf("probe mixed CLI and Pi grants or refreshed tokens: %+v", rows)
	}
}

// TestDoctorProbeReportsTheRegistry: the workspace's Registry matters to a
// harness that takes its skills, with or without a Gateway install.
func TestDoctorProbeReportsTheRegistry(t *testing.T) {
	f := newFixture(t)
	f.login()

	f.accounts.directory.Store(new(strings.Replace(workspacesJSON, meProducts(true),
		`[{"product":"heps","active":false}]`, 1)))

	for harness, takesSkills := range map[string]bool{"cursor": true, "hermes": true, "kiro": false} {
		out := f.mustRun("", "doctor", "--harness", harness, "--env", "qa", "--probe", "--json")
		rows := doctorRows(t, out, harness, "qa", "")

		row, reported := rows["cli.product.registry"]
		if reported != takesSkills || takesSkills && row.Reason != "product_disabled" {
			t.Errorf("%s: Registry product %+v", harness, row)
		}

		if _, gateway := rows["cli.product.gateway"]; gateway != (harness == "hermes") {
			t.Errorf("%s: Gateway product reported = %v", harness, gateway)
		}
	}
}

// Exercise the command against the issuer's real fixture credentials, with
// a transport for the new Gateway identity routes and the fixture Accounts API.
func doctorProbe(
	ctx context.Context,
	f *fixture,
	harness string,
	serve func(*http.Request) (*http.Response, error),
) (string, int) {
	f.t.Helper()

	var stdout, stderr bytes.Buffer

	env := &cli.Env{
		Source: f.source(), AccountHome: f.home, Keyring: f.ring, Stdout: &stdout, Stderr: &stderr,
		Gateway: &cli.GatewayHooks{
			Profile: func(name string) (gateway.Profile, error) {
				p, err := gateway.LookupProfile(name)
				p.Gateway, p.Issuer, p.AccountsAPI = f.gateway.URL, f.gateway.URL, f.accountsURL

				return p, err
			},
			HTTP: &http.Client{Transport: todoRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					f.t.Fatal("unexpected non-GET request")
				}

				if req.URL.String() == f.accountsURL+"/v1/me/workspaces" {
					return f.accounts.Client().Transport.RoundTrip(req)
				}

				if req.URL.Scheme+"://"+req.URL.Host != f.gateway.URL {
					f.t.Fatal("unexpected origin")
				}

				return serve(req)
			})},
		},
	}
	code := cli.Execute(ctx, env, []string{"doctor", "--harness", harness, "--env", "qa", "--probe", "--json"})

	for _, secret := range []string{testKey, "Bearer ", userCode, f.issuer.refreshToken(), "private.invalid", "SENSITIVE"} {
		if secret != "" && strings.Contains(stdout.String()+stderr.String(), secret) {
			f.t.Fatal("diagnostic leaked a credential or server text")
		}
	}

	if code == 0 && stderr.Len() != 0 {
		f.t.Fatal("unexpected diagnostics on stderr")
	}

	return stdout.String(), code
}

func doctorResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestDoctorComparesOnlyLiveGatewayIdentity(t *testing.T) {
	for _, mode := range []string{"login", "key"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			f.login()

			harness, identity := "claude-code", "/v1/session/self"
			if mode == "key" {
				harness, identity = "omp", "/v1/credentials/self"
				f.mustRun(testKey, "install", "--harness", harness, "--auth", "key", "--key-stdin", "--yes")
			} else {
				f.mustRun("", "install", "--harness", harness, "--yes")
			}

			before, secrets := f.snapshot(), maps.Clone(f.ring.secrets)
			refreshes := f.issuer.refreshes.Load()
			f.accounts.directory.Store(new(strings.ReplaceAll(workspacesJSON, "Acme QA", "Beta")))

			for _, workspace := range []string{betaWorkspace, acmeWorkspace} {
				out, code := doctorProbe(t.Context(), f, harness, func(req *http.Request) (*http.Response, error) {
					auth := req.Header.Get("Authorization")
					if mode == "key" && auth != "Bearer "+testKey ||
						mode == "login" && !f.issuer.validAccess(auth, gatewayAudience) {
						t.Fatal("wrong credential for the active Gateway installation")
					}

					switch req.URL.Path {
					case identity:
						return doctorResponse(200, `{"workspace_id":"`+workspace+`","secret":"SENSITIVE"}`), nil
					case "/v1/models":
						return doctorResponse(200, modelList), nil
					default:
						t.Fatalf("unexpected request %s", req.URL.Path)
						return nil, errors.New("unexpected request")
					}
				})
				if code != 0 {
					t.Fatalf("probe exited %d", code)
				}

				profile := ""
				if harness == "omp" {
					profile = "default"
				}

				rows := doctorRows(t, out, harness, "qa", profile)
				if rows["cli.workspace"].Workspace != acmeWorkspace ||
					rows["gateway.workspace"].Workspace != workspace ||
					rows["gateway.catalog"].Reason != "models_listed" ||
					rows["gateway.turn"].State != "skipped" {
					t.Fatalf("incorrect workspace or inference evidence: %+v", rows)
				}

				want := "workspace_mismatch"
				if workspace == acmeWorkspace {
					want = "match"
				}

				if rows["gateway.comparison"].Reason != want {
					t.Fatalf("wrong comparison for workspace IDs with equal names: %+v", rows)
				}
			}

			assertSame(t, before, f.snapshot(), "doctor --probe")

			if !maps.Equal(f.ring.secrets, secrets) || f.issuer.refreshes.Load() != refreshes {
				t.Fatal("probe refreshed or stored credentials")
			}
		})
	}
}

func TestDoctorProbeNoEvidenceOnFailure(t *testing.T) {
	f := newFixture(t)
	f.login()
	f.mustRun(testKey, "install", "--harness", "omp", "--auth", "key", "--key-stdin", "--yes")

	for _, tc := range []struct {
		status int
		reason string
	}{
		{0, "service_unreachable"},
		{200, "workspace_unconfirmed"},
		{401, "credential_refused"},
		{403, "permission_denied"},
		{404, "unsupported_by_service"},
		{405, "unsupported_by_service"},
	} {
		out, code := doctorProbe(t.Context(), f, "omp", func(req *http.Request) (*http.Response, error) {
			if _, bounded := req.Context().Deadline(); !bounded {
				t.Fatal("unbounded service probe")
			}

			if tc.status == 0 {
				return nil, errors.New("offline: https://private.invalid/?code=SENSITIVE")
			}

			return doctorResponse(tc.status, `{"workspace_id":"SENSITIVE","error":"Bearer `+testKey+`"}`), nil
		})
		if code != 0 {
			t.Fatalf("failed probe exited %d", code)
		}

		rows := doctorRows(t, out, "omp", "qa", "default")
		if row := rows["gateway.workspace"]; row.Workspace != "" || row.Reason != tc.reason ||
			rows["gateway.comparison"].State != "unknown" {
			t.Fatalf("refusal treated as evidence: %+v", row)
		}

		// A Gateway without the identity route cannot answer on a retry.
		if row := rows["gateway.workspace"]; tc.reason == "unsupported_by_service" && row.Action != "" {
			t.Fatalf("a missing route suggested a retry: %+v", row)
		}
	}

	// A Gateway without the identity route still answers for the catalog:
	// only the workspace check is unsupported.
	out, code := doctorProbe(t.Context(), f, "omp", func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/models" {
			return doctorResponse(200, modelList), nil
		}

		return doctorResponse(404, `{"error":"not found"}`), nil
	})
	if rows := doctorRows(t, out, "omp", "qa", "default"); code != 0 ||
		rows["gateway.workspace"].Reason != "unsupported_by_service" ||
		rows["gateway.catalog"].Reason != "models_listed" || rows["gateway.session"].Reason != "authenticated" ||
		rows["gateway.comparison"].State != "unknown" {
		t.Fatalf("a missing identity route hid the catalog: %d %+v", code, rows)
	}

	// Without the identity route, the catalog is the first to check the
	// credential: a 401 refuses the credential, a 403 a grant.
	for _, tc := range []struct {
		status          int
		session, reason string
	}{
		{401, "credential_refused", "credential_refused"},
		{403, "key_present", "catalog_refused"},
	} {
		out, _ = doctorProbe(t.Context(), f, "omp", func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v1/models" {
				return doctorResponse(tc.status, `{"error":"refused"}`), nil
			}

			return doctorResponse(404, `{"error":"not found"}`), nil
		})
		if rows := doctorRows(t, out, "omp", "qa", "default"); rows["gateway.session"].Reason != tc.session ||
			rows["gateway.catalog"].Reason != tc.reason {
			t.Fatalf("catalog HTTP %d after a missing identity route: %+v", tc.status, rows)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out, code = doctorProbe(ctx, f, "omp", func(req *http.Request) (*http.Response, error) {
		cancel()

		return nil, req.Context().Err()
	})
	if code != int(exit.Interrupted) || out != "" {
		t.Fatalf("canceled probe emitted a report or exited %d", code)
	}
}

func TestDoctorCodexAlternateSelectionIsNotBroken(t *testing.T) {
	f := newFixture(t)
	f.codexVersion = "codex-cli 0.172.0"
	f.mustRun("", "install", "--harness", "codex", "--yes", "--make-default")

	const path = ".codex/config.toml"

	f.write(path, strings.Replace(f.read(path), "hep-qa-infra", "another-provider", 1))

	out := f.mustRun("", "doctor", "--harness", "codex", "--env", "qa", "--json")

	rows := doctorRows(t, out, "codex", "qa", "")
	if rows["gateway.config"].Reason != "configured" ||
		rows["gateway.selection"].Reason != "another_provider_configured" ||
		rows["gateway.selection"].State == "failed" ||
		strings.Contains(out, "another-provider") {
		t.Fatalf("provider configuration confused with active selection: %+v", rows)
	}
}

// TestDoctorCodexKeyModeOtherProviderIsNotDamage: in key mode
// --make-default also sets model and model_catalog_json. Pointing Codex at
// another provider, or back to its built-in one, changes them together: a
// selection, not damage. Changing the model alone, with hep's provider still
// selected, stays a configuration change.
func TestDoctorCodexKeyModeOtherProviderIsNotDamage(t *testing.T) {
	const path = ".codex/config.toml"

	line := func(key string) *regexp.Regexp { return regexp.MustCompile(`(?m)^` + key + ` = .*\n`) }

	for _, tc := range []struct {
		edit   func(string) string
		name   string
		reason string
	}{
		{
			name: "another provider", reason: "another_provider_configured",
			edit: func(c string) string {
				c = line("model_provider").ReplaceAllString(c, "model_provider = \"openai\"\n")
				c = line("model").ReplaceAllString(c, "model = \"gpt-5.5-codex\"\n")

				return line("model_catalog_json").ReplaceAllString(c, "")
			},
		},
		{
			name: "built-in provider", reason: "another_provider_configured",
			edit: func(c string) string {
				return line("model_catalog_json").ReplaceAllString(line("model_provider").ReplaceAllString(c, ""), "")
			},
		},
		{
			name: "model alone", reason: "configuration_changed",
			edit: func(c string) string { return line("model").ReplaceAllString(c, "model = \"gpt-5.5-codex\"\n") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.codexVersion = "codex-cli 0.172.0"
			f.mustRun(testKey, "install", "--harness", "codex", "--auth", "key", "--key-stdin", "--yes",
				"--make-default")

			before := f.read(path)
			if after := tc.edit(before); after == before {
				t.Fatalf("the edit changed nothing in:\n%s", before)
			} else {
				f.write(path, after)
			}

			rows := doctorRows(
				t,
				f.mustRun("", "doctor", "--harness", "codex", "--env", "qa", "--json"),
				"codex",
				"qa",
				"",
			)

			switch tc.reason {
			case "configuration_changed":
				if rows["gateway.config"].Reason != tc.reason {
					t.Fatalf(
						"a changed model with hep's provider selected is not reported: %+v",
						rows["gateway.config"],
					)
				}
			default:
				if rows["gateway.config"].Reason != "configured" || rows["gateway.selection"].Reason != tc.reason ||
					rows["gateway.selection"].State == "failed" {
					t.Fatalf("another provider reported as damage: %+v", rows)
				}
			}
		})
	}
}

// stdinTrap fails the test when a command reads stdin.
type stdinTrap struct{ t *testing.T }

func (s stdinTrap) Read([]byte) (int, error) {
	s.t.Error("doctor read stdin")

	return 0, io.EOF
}

// TestDoctorNeverPrompts: in a terminal, with or without --probe, doctor
// neither reads stdin nor opens a browser, even signed out with nothing
// installed.
func TestDoctorNeverPrompts(t *testing.T) {
	f := newFixture(t)
	f.terminal, f.stdin = true, stdinTrap{t}
	f.openURL = func(context.Context, string) error {
		t.Error("doctor opened a browser")

		return nil
	}

	for _, extra := range [][]string{nil, {"--json"}, {"--probe"}} {
		args := append([]string{"doctor", "--harness", "codex", "--env", "qa"}, extra...)
		if _, stderr, code := f.run("", args...); code != 0 {
			t.Fatalf("%q = %d: %s", args, code, stderr)
		}
	}
}

// TestDoctorHumanAndJSONAgree: every check of the JSON report has one line
// in the human report with the same state, reason, source, action and
// workspace.
func TestDoctorHumanAndJSONAgree(t *testing.T) {
	f := newFixture(t)
	f.login()
	f.mustRun(testKey, "install", "--harness", "omp", "--auth", "key", "--key-stdin", "--yes")

	text := f.mustRun("", "doctor", "--harness", "omp", "--env", "qa")
	rows := doctorRows(t, f.mustRun("", "doctor", "--harness", "omp", "--env", "qa", "--json"), "omp", "qa", "default")
	spaced := func(s string) string { return strings.ReplaceAll(s, "_", " ") }

	for id, row := range rows {
		var found string

		for line := range strings.Lines(text) {
			if strings.HasPrefix(line, id+" ") {
				found = line
			}
		}

		if found == "" || !strings.Contains(found, " "+spaced(row.State)+" ") ||
			!strings.Contains(found, spaced(row.Reason)+" ["+spaced(row.Source)) ||
			row.Action != "" && !strings.Contains(found, "next: "+spaced(row.Action)) ||
			row.Workspace != "" && !strings.Contains(found, row.Workspace) {
			t.Fatalf("%s: JSON %+v, text %q", id, row, found)
		}
	}
}

func TestDoctorLateIdentityDoesNotFollowSwitch(t *testing.T) {
	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "--harness", "claude-code", "--yes")

	out, code := doctorProbe(t.Context(), f, "claude-code", func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/v1/session/self" {
			f.mustRun("", "workspaces", "use", betaWorkspace)

			return doctorResponse(200, `{"workspace_id":"`+acmeWorkspace+`"}`), nil
		}

		return doctorResponse(200, modelList), nil
	})
	if code != 0 || strings.Contains(out, acmeWorkspace) || strings.Contains(out, betaWorkspace) {
		t.Fatal("late identity response was applied after a workspace switch")
	}

	rows := doctorRows(t, out, "claude-code", "qa", "")
	if rows["cli.workspace"].State != "stale" || rows["gateway.workspace"].State != "stale" ||
		rows["gateway.comparison"].State != "unknown" {
		t.Fatal("late identity response was considered usable")
	}
}

func TestDoctorMalformedRecordsDoNotLeakOrDisableOtherChecks(t *testing.T) {
	f := newFixture(t)
	f.write(".config/hep/gateway/install.json", `{"version":4,"installs":{"SENSITIVE":{"env":"qa"}}}`)
	f.write("project/.git/HEAD", "ref: refs/heads/main")
	f.write("project/.brain.yaml", "version: 1\nproject: SENSITIVE\nredirect: https://private.invalid\n")

	for _, format := range [][]string{nil, {"--json"}} {
		out, stderr, code := f.run("", append([]string{"doctor", "--harness", "pi", "--env", "qa"}, format...)...)
		if code != 0 || stderr != "" || strings.Contains(out, "SENSITIVE") || strings.Contains(out, "private.invalid") {
			t.Fatal("malformed configuration was leaked or prevented diagnostics")
		}

		if len(format) > 0 {
			rows := doctorRows(t, out, "pi", "qa", "")
			if rows["gateway.config"].Reason != "manifest_unreadable" ||
				rows["brain.config"].Reason != "invalid_configuration" ||
				rows["cli.session"].Reason != "signed_out" {
				t.Fatal("malformed configuration misreported as absent")
			}
		}
	}
}

func TestDoctorRefusedOrExpiredAccessNeverRefreshes(t *testing.T) {
	f := newFixture(t)
	f.login()
	f.accounts.refusal.Store(new("session_ended"))

	credentials := maps.Clone(f.ring.secrets)
	requests, refreshes := f.accounts.reads.Load(), f.issuer.refreshes.Load()

	for _, reason := range []string{"credential_refused", "no_cached_access"} {
		out := f.mustRun("", "doctor", "--env", "qa", "--harness", "kiro", "--probe", "--json")

		rows := doctorRows(t, out, "kiro", "qa", "")
		if rows["cli.workspace"].Reason != reason || strings.Contains(out, acmeWorkspace) {
			t.Fatalf("failed probe substituted an unverified workspace: %+v", rows["cli.workspace"])
		}

		f.shift(24 * time.Hour)
	}

	if f.accounts.reads.Load() != requests+1 || f.issuer.refreshes.Load() != refreshes ||
		!maps.Equal(credentials, f.ring.secrets) {
		t.Fatal("doctor retried a refused request, refreshed or changed credentials")
	}
}

// TestDoctorWithoutKeyring: without an OS credential store nobody has signed
// in; a sign-in hep kept in one that is locked now is there but unreadable.
func TestDoctorWithoutKeyring(t *testing.T) {
	t.Parallel()

	for reason, signIn := range map[string]bool{"signed_out": false, "credential_unreadable": true} {
		f := newFixture(t)
		if signIn {
			f.login()
		}

		f.keyringDown = true

		out := f.mustRun("", "doctor", "--harness", "claude-code", "--env", "qa", "--json")
		if row := doctorRows(t, out, "claude-code", "qa", "")["cli.session"]; row.Reason != reason {
			t.Errorf("signed in before: %v: cli.session = %+v, want %s", signIn, row, reason)
		}
	}
}
