package cli_test

import (
	"bytes"
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const testKey = "hep-v1-fixturesecretkey0123456789"

// memRing is an in-memory OS credential store; each test owns its own, used
// from one goroutine.
type memRing struct{ secrets map[string]string }

func (m memRing) Get(service, user string) (string, error) {
	if secret, ok := m.secrets[service+"/"+user]; ok {
		return secret, nil
	}

	return "", credentials.ErrNotFound
}

func (m memRing) Set(service, user, secret string) error {
	m.secrets[service+"/"+user] = secret

	return nil
}

func (m memRing) Delete(service, user string) error {
	delete(m.secrets, service+"/"+user)

	return nil
}

// fixture is a home directory with every harness on PATH and a local fake
// gateway.
type fixture struct {
	t        *testing.T
	home     string
	ring     memRing
	gateway  *httptest.Server
	requests atomic.Int64
	env      config.Source
}

const modelList = `{"data":[
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","members":["anthropic/claude-opus-5.5"]},
 {"id":"anthropic/claude-opus-5.5","model_slug":"claude-opus-5.5","context_length":200000,
  "supported_endpoint_types":["anthropic"],"supported_reasoning_levels":["none","low","high"]},
 {"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]},
 {"id":"openai/gpt-5.5","model_slug":"gpt-5.5","context_length":400000,
  "supported_endpoint_types":["openai"],"supported_reasoning_levels":["low","medium","high"]},
 {"id":"local/qwen","model_slug":null,"name":"Qwen","context_length":32000,"supported_endpoint_types":["openai"]}
]}`

func newFixture(t *testing.T) *fixture {
	t.Helper()

	f := &fixture{t: t, home: t.TempDir(), ring: memRing{secrets: map[string]string{}}}
	f.gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)

		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if _, err := w.Write([]byte(modelList)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(f.gateway.Close)

	bin := filepath.Join(f.home, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"omp", "claude", "codex", "opencode", "pi"} {
		//nolint:gosec // G306: a fake harness executable.
		if err := os.WriteFile(
			filepath.Join(bin, name),
			[]byte("#!/bin/sh\n"),
			0o700,
		); err != nil {
			t.Fatal(err)
		}
	}

	return f
}

// codexBundled is `codex debug models --bundled`, after a stderr line.
const codexBundled = "WARN something\n" + `{"models":[{"slug":"gpt-6","base_instructions":"other"},` +
	`{"slug":"gpt-5.5","base_instructions":"You are Codex."}]}`

var versions = map[string]string{
	"omp": "omp/19.1.1", "claude": "2.1.309 (Claude Code)", "codex": "codex-cli 0.164.0",
	"opencode": "2.1.3", "pi": "1.5.2",
}

func (f *fixture) run(stdin string, args ...string) (stdout, stderr string, code int) {
	f.t.Helper()

	var out, errs bytes.Buffer

	env := &cli.Env{
		Stdin:      strings.NewReader(stdin),
		Stdout:     &out,
		Stderr:     &errs,
		Source:     f.source(),
		Keyring:    f.ring,
		Terminal:   func(any) bool { return false },
		Executable: func() (string, error) { return "/opt/hep/bin/hep", nil },
		Getwd:      func() (string, error) { return filepath.Join(f.home, "project"), nil },
		Gateway: &cli.GatewayHooks{
			Profile: func(name string) (gateway.Profile, error) {
				profile, err := gateway.LookupProfile(name)
				profile.Gateway = f.gateway.URL

				return profile, err
			},
			Run: func(_ context.Context, path string, args ...string) ([]byte, error) {
				if len(args) > 0 && args[0] == "debug" {
					return []byte(codexBundled), nil
				}

				return []byte(versions[filepath.Base(path)]), nil
			},
			HTTP: f.gateway.Client(),
		},
	}
	code = cli.Execute(context.Background(), env, args)

	return out.String(), errs.String(), code
}

// source is the fixture environment plus f.env.
func (f *fixture) source() config.Source {
	source := config.Source{
		"HOME": f.home, "PATH": filepath.Join(f.home, "bin"), "XDG_CONFIG_HOME": filepath.Join(f.home, ".config"),
	}
	for name, value := range f.env {
		source[name] = value
	}

	return source
}

func (f *fixture) path(rel string) string { return filepath.Join(f.home, rel) }

func (f *fixture) write(rel, body string) {
	f.t.Helper()

	if err := os.MkdirAll(filepath.Dir(f.path(rel)), 0o700); err != nil {
		f.t.Fatal(err)
	}

	if err := os.WriteFile(f.path(rel), []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) read(rel string) string {
	f.t.Helper()

	body, err := os.ReadFile(f.path(rel))
	if err != nil {
		f.t.Fatal(err)
	}

	return string(body)
}

func (f *fixture) exists(rel string) bool {
	_, err := os.Stat(f.path(rel))

	return err == nil
}

// snapshot is every regular file under home but the fake binaries.
func (f *fixture) snapshot() map[string]string {
	f.t.Helper()

	files := map[string]string{}

	err := filepath.WalkDir(f.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasPrefix(path, f.path("bin")) {
			return err
		}

		body, err := os.ReadFile(path) //nolint:gosec // G122: a test fixture tree.
		files[strings.TrimPrefix(path, f.home+"/")] = string(body)

		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}

	return files
}

// harnessCase is one harness: its user's existing configuration, the files
// hep writes, one managed value a user can edit, and what the install must
// contain.
type harnessCase struct {
	edit     func(body string) string
	existing map[string]string
	id       string
	edited   string
	want     map[string][]string
	created  []string
}

var harnessCases = []harnessCase{
	{
		id: "omp",
		existing: map[string]string{
			".omp/agent/models.yml": "# my providers\nproviders:\n  local:\n    baseUrl: http://localhost:1234/v1 # lm studio\n",
		},
		want: map[string][]string{".omp/agent/models.yml": {
			"# my providers", "# lm studio", "hep-qa:", "!/opt/hep/bin/hep gateway token --harness omp --env qa",
			"X-Harness-ID: omp", "type: proxy",
		}},
		edited: ".omp/agent/models.yml",
		edit:   func(body string) string { return strings.Replace(body, "type: proxy", "type: none", 1) },
	},
	{
		id: "claude-code",
		existing: map[string]string{
			".claude/settings.json": "{\n  // mine\n  \"theme\": \"dark\",\n  \"env\": {\"FOO\": \"bar\"}\n}\n",
		},
		want: map[string][]string{".claude/settings.json": {
			`"theme": "dark"`,
			`"FOO": "bar"`,
			`"apiKeyHelper": "/opt/hep/bin/hep gateway token --harness claude-code --env qa"`,
			`"ANTHROPIC_CUSTOM_HEADERS": "X-Harness-ID: claude-code"`,
		}},
		edited: ".claude/settings.json",
		edit:   func(body string) string { return strings.Replace(body, `"600000"`, `"1"`, 1) },
	},
	{
		id: "codex",
		existing: map[string]string{
			".codex/config.toml": "# codex\nmodel = \"gpt-5\"\n\n[mcp_servers.docs]\ncommand = \"docs\"\n",
		},
		created: []string{".codex/hep-qa.models.json", ".codex/hep-qa.config.toml"},
		want: map[string][]string{
			".codex/config.toml": {
				"# codex",
				`model = "gpt-5"`,
				"[mcp_servers.docs]",
				"[model_providers.hep-qa]",
				`wire_api = "responses"`,
				`command = "/opt/hep/bin/hep"`,
				`args = ["gateway", "token", "--harness", "codex", "--env", "qa"]`,
			},
			".codex/hep-qa.config.toml": {
				`model_provider = "hep-qa"`,
				`model = "claude-opus-5.5"`,
				`web_search = "disabled"`,
			},
			".codex/hep-qa.models.json": {
				`"slug": "claude-opus-5.5"`, `"slug": "gpt-5.5"`, `"slug": "local/qwen"`,
				`"base_instructions": "You are Codex."`,
			},
		},
		edited: ".codex/config.toml",
		edit: func(body string) string {
			return strings.Replace(body, `wire_api = "responses"`, `wire_api = "chat"`, 1)
		},
	},
	{
		id: "opencode",
		existing: map[string]string{
			".config/opencode/opencode.json": "{\n  \"$schema\": \"https://opencode.ai/config.json\",\n  \"theme\": \"tokyonight\"\n}\n",
		},
		created: []string{".config/hep/credentials/opencode-hep-qa.key"},
		want: map[string][]string{".config/opencode/opencode.json": {
			`"theme": "tokyonight"`, `"package": "@opencode/ai/providers/openai-compatible"`,
			`"apiKey": "{file:`, `opencode-hep-qa.key}`, `"X-Harness-ID": "opencode"`, `"output": 16384`,
		}},
		edited: ".config/opencode/opencode.json",
		edit:   func(body string) string { return strings.Replace(body, `"output": 16384`, `"output": 1`, 1) },
	},
	{
		id: "pi",
		existing: map[string]string{
			".pi/agent/models.json": "{\n  \"providers\": {\n    \"ollama\": {\"baseUrl\": \"http://localhost:11434/v1\", \"api\": \"openai-completions\"}\n  }\n}\n",
		},
		want: map[string][]string{".pi/agent/models.json": {
			`"ollama"`, `"hep-qa"`, `"apiKey": "!/opt/hep/bin/hep gateway token --harness pi --env qa"`,
			`"api": "anthropic-messages"`, `"id": "gpt-5.5"`,
		}},
		edited: ".pi/agent/models.json",
		edit: func(body string) string {
			return strings.Replace(body, `"X-Harness-ID": "pi"`, `"X-Harness-ID": "me"`, 1)
		},
	},
}

func TestGatewayInstallPerHarness(t *testing.T) {
	t.Parallel()

	for _, hc := range harnessCases {
		t.Run(hc.id, func(t *testing.T) {
			t.Parallel()

			for _, fresh := range []bool{false, true} {
				for _, edited := range []bool{false, true} {
					f := newFixture(t)

					if !fresh {
						for rel, body := range hc.existing {
							f.write(rel, body)
						}
					}

					before := f.snapshot()
					f.installAndCheck(hc, fresh)

					if edited {
						f.conflictAndForce(hc)
					}

					f.uninstallRestores(hc, before, edited)
				}
			}
		})
	}
}

func (f *fixture) installAndCheck(hc harnessCase, fresh bool) {
	t := f.t
	t.Helper()

	stdout, stderr, code := f.run(testKey, "gateway", "install", "--harness", hc.id, "--key-stdin", "--yes")
	if code != 0 {
		t.Fatalf("install (fresh=%v) = %d, %q, %q", fresh, code, stdout, stderr)
	}

	for rel, fragments := range hc.want {
		body := f.read(rel)
		for _, fragment := range fragments {
			if fresh && strings.Contains(hc.existing[rel], fragment) {
				continue
			}

			if !strings.Contains(body, fragment) {
				t.Fatalf("%s lacks %q:\n%s", rel, fragment, body)
			}
		}
	}

	for _, rel := range hc.created {
		if !f.exists(rel) {
			t.Fatalf("%s was not written", rel)
		}
	}

	if !f.keyStored() {
		t.Fatal("the key was not stored")
	}

	// Idempotent: a second run changes nothing (no key on stdin: it is stored).
	snapshot := f.snapshot()

	stdout, stderr, code = f.run("", "gateway", "install", "--harness", hc.id, "--yes")
	if code != 0 || !strings.Contains(stdout, "up to date") {
		t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, snapshot, f.snapshot(), "re-install")

	// The token helper gives the harness the stored key.
	stdout, _, code = f.run("", "gateway", "token", "--harness", hc.id)
	if code != 0 || stdout != testKey {
		t.Fatalf("token = %d", code)
	}
}

func (f *fixture) keyStored() bool {
	return len(f.ring.secrets) > 0
}

func (f *fixture) conflictAndForce(hc harnessCase) {
	t := f.t
	t.Helper()

	edited := hc.edit(f.read(hc.edited))
	if edited == f.read(hc.edited) {
		t.Fatalf("the edit did not change %s", hc.edited)
	}

	f.write(hc.edited, edited)

	_, stderr, code := f.run("", "gateway", "install", "--harness", hc.id, "--yes")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "--force") {
		t.Fatalf("install over an edit = %d, %q", code, stderr)
	}

	if f.read(hc.edited) != edited {
		t.Fatal("a refused install wrote anyway")
	}

	_, stderr, code = f.run("", "gateway", "uninstall", "--harness", hc.id, "--yes")
	if code != int(exit.Conflict) {
		t.Fatalf("uninstall over an edit = %d, %q", code, stderr)
	}

	_, stderr, code = f.run("", "gateway", "install", "--harness", hc.id, "--yes", "--force")
	if code != 0 || f.read(hc.edited) == edited {
		t.Fatalf("install --force = %d, %q", code, stderr)
	}
}

// uninstallRestores requires every file as it was before the install. Only
// after a person edited a file between hep's writes (edited) does its backup
// stay next to it.
func (f *fixture) uninstallRestores(hc harnessCase, before map[string]string, edited bool) {
	t := f.t
	t.Helper()

	stdout, stderr, code := f.run("", "gateway", "uninstall", "--harness", hc.id, "--yes", "--logout")
	if code != 0 {
		t.Fatalf("uninstall = %d, %q, %q", code, stdout, stderr)
	}

	after := f.snapshot()
	// hep's manifest stays under ~/.config/hep; everything else must be
	// exactly as before.
	for rel := range after {
		manifest := rel == ".config/hep/gateway/install.json"
		backup := edited && strings.HasPrefix(rel, hc.edited+".hep-backup-")

		if manifest || backup {
			delete(after, rel)
		}
	}

	assertSame(t, before, after, "uninstall")

	if f.keyStored() {
		t.Fatal("uninstall --logout kept the key")
	}
}

func assertSame(t *testing.T, want, got map[string]string, what string) {
	t.Helper()

	for rel, body := range want {
		if got[rel] != body {
			t.Fatalf("%s changed %s:\nwant %q\ngot  %q", what, rel, body, got[rel])
		}
	}

	for rel := range got {
		if _, ok := want[rel]; !ok {
			t.Fatalf("%s left %s: %q", what, rel, got[rel])
		}
	}
}

// TestGatewayConfigsHoldNoKey installs every harness and greps every file
// written outside hep's credential directory for the key.
func TestGatewayConfigsHoldNoKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for _, hc := range harnessCases {
		for rel, body := range hc.existing {
			f.write(rel, body)
		}
	}

	stdout, stderr, code := f.run(testKey, "gateway", "install", "--yes", "--key-stdin",
		"--harness", "omp,claude-code,codex,opencode,pi")
	if code != 0 || strings.Contains(stdout+stderr, testKey) {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	for _, args := range [][]string{
		{"gateway", "status"},
		{"gateway", "status", "--json"},
		{"gateway", "install", "--yes", "--dry-run", "--harness", "omp,claude-code,codex,opencode,pi"},
	} {
		stdout, stderr, _ = f.run("", args...)
		if strings.Contains(stdout+stderr, testKey) {
			t.Fatalf("%q printed the key", args)
		}
	}

	secretFiles := 0

	for rel, body := range f.snapshot() {
		if !strings.Contains(body, testKey) {
			continue
		}

		if rel != ".config/hep/credentials/opencode-hep-qa.key" {
			t.Fatalf("%s holds the key", rel)
		}

		secretFiles++

		info, err := os.Stat(f.path(rel))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s is not mode 0600", rel)
		}
	}

	if secretFiles != 1 {
		t.Fatalf("OpenCode's key file is missing (%d)", secretFiles)
	}
}

func TestGatewayInstallOMPProfile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		env  config.Source
		file string
	}{
		{config.Source{"OMP_PROFILE": "work"}, ".omp/profiles/work/agent/models.yml"},
		{config.Source{"PI_PROFILE": "work"}, ".omp/profiles/work/agent/models.yml"},
		{config.Source{"OMP_PROFILE": "default", "PI_PROFILE": "work"}, ".omp/agent/models.yml"},
		{config.Source{"OMP_PROFILE": "work", "PI_CODING_AGENT_DIR": "elsewhere"}, ".omp/profiles/work/agent/models.yml"},
		{config.Source{"PI_CODING_AGENT_DIR": "elsewhere"}, "elsewhere/models.yml"},
	} {
		f := newFixture(t)
		f.env = tc.env

		if _, stderr, code := f.run(
			testKey,
			"gateway",
			"install",
			"--yes",
			"--key-stdin",
			"--harness",
			"omp",
		); code != 0 {
			t.Fatalf("%v: install = %d, %q", tc.env, code, stderr)
		}

		if !f.exists(tc.file) {
			t.Fatalf("%v: %s missing", tc.env, tc.file)
		}
	}
}

func TestGatewayInstallRefusesBadKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, _, code := f.run("hep-v1-wrong", "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")
	if code != int(exit.Auth) || f.exists(".omp/agent/models.yml") || f.keyStored() {
		t.Fatalf("install with a refused key = %d", code)
	}

	_, _, code = f.run("sk-other", "gateway", "install", "--yes", "--key-stdin", "--harness", "omp")
	if code != int(exit.Usage) {
		t.Fatalf("install with a non-hep key = %d", code)
	}
}

func TestGatewayTokenRefusesTerminal(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	ring := memRing{secrets: map[string]string{}}

	code := cli.Execute(context.Background(), &cli.Env{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Keyring: ring,
		Source:   config.Source{"HOME": t.TempDir()},
		Terminal: func(any) bool { return true },
	}, []string{"gateway", "token", "--harness", "omp"})
	if code != int(exit.Blocked) || strings.Contains(out.String(), testKey) {
		t.Fatalf("token to a terminal = %d", code)
	}
}
