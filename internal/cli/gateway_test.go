package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	testKey = "hep_fixturesecretkey0123456789fixturesecretkey0123456789fixturesecretkey0123456789fixturesec"
	// testKey2 is a second key the fixture gateway accepts (a key change).
	testKey2 = "hep_fixturesecondkey9876543210fixturesecondkey9876543210fixturesecondkey9876543210fixturesec"
	// unknownKey has a scoped key's shape, but the fixture gateway refuses it.
	unknownKey = "hep_unknownkey0123456789unknownkey0123456789unknownkey0123456789unknownkey0123456789unknownk"
)

// memRing is an in-memory OS credential store; each test owns its own, used
// from one goroutine. get, when set, runs on every read, with its name.
type memRing struct {
	secrets map[string]string
	get     func(user string)
}

func (m memRing) Get(service, user string) (string, error) {
	if m.get != nil {
		m.get(user)
	}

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
	// models replaces the fixture's model listing when set.
	models string
	// claudeCodeModels replaces it for Claude Code when set.
	claudeCodeModels string
	// refusal, when set, is the problem body of a 403 to every admitted
	// model listing request.
	refusal string
	// stdin replaces run's stdin, and terminal makes it interactive.
	stdin    io.Reader
	terminal bool
	// tty, when set, is the pseudo-terminal run's stdin and stderr are.
	tty *os.File
	// stdout also receives what run writes to stdout, as it is written, the way a
	// harness reads a server's answers.
	stdout io.Writer
	// onRingGet runs on every keyring read, with the secret's name.
	onRingGet func(user string)
	// readSecret is the terminal's no-echo prompt; nil has none.
	readSecret func(prompt string) ([]byte, error)
	openURL    func(context.Context, string) error
	// github, when set, answers the requests to github.com, which otherwise
	// fail like any other that leaves the test servers.
	github func(*http.Request) (*http.Response, error)
	// cwd replaces the working directory (relative to home) when set; it
	// defaults to "project".
	cwd string
	// self is the hep executable the commands run as.
	self string
	// issuer is the fake hepaccount issuer, on the gateway's origin.
	issuer *fakeIssuer
	// now replaces the clock when set.
	now        func() time.Time
	beforePoll func()
	// codexVersion replaces Codex's version when set, and codexModels the
	// gateway's Codex catalog.
	codexVersion, codexModels string
	// grokVersion replaces Grok Build's version when set.
	grokVersion string
	// codexChecks replaces how long an install may ask about Codex, and
	// onCodexCheck, when set, runs as each of those two requests arrives.
	codexChecks time.Duration
	// pluginLimit replaces how long a tool's plugin command may take.
	pluginLimit time.Duration
	// plugins are the hepos plugin's releases, pluginVersion the one the tools
	// install ("": fakeVersion), and stuck a tool whose updates do nothing.
	plugins       *fakeReleases
	pluginVersion string
	stuck         string
	onCodexCheck  func(r *http.Request)
	// ran records the harness commands hep ran (beyond version checks), and
	// onHarness, when set, acts out each one as the harness would.
	ran       *[]string
	onHarness func(name string, args []string) error
	// keyringDown makes the OS credential store unreachable.
	keyringDown bool
	// silentRing, when set, makes it answer no read, and counts them.
	silentRing *atomic.Int64
	// keyLimit replaces how long an uninstall may ask it for a key.
	keyLimit time.Duration
	// openCodeAuth is what `opencode auth list --format json` prints.
	openCodeAuth string
	// deleteFails makes the OS credential store refuse deletions.
	deleteFails bool
	// unreadable is a secret the OS credential store cannot read now, while
	// it answers for every other.
	unreadable string
	// unwritable is a secret the OS credential store refuses to store now.
	unwritable string
	// ctx replaces the command's context when set.
	ctx                   context.Context
	useDefaultEnvironment bool
	// hepm replaces hepos MCP Gateway's origin when set.
	hepm string
	// registryURL replaces hepos Registry's API and git origins when set,
	// agnthub the pinned agnthub release, and skillsTree the pinned skills
	// CLI's tree hash.
	registryURL string
	// flowsURL replaces hepos Flows' API origin when set.
	flowsURL string
	// accountsURL replaces Accounts' account API origin when set; accounts
	// is the fake serving it.
	accountsURL string
	accounts    *fakeAccounts
	// brainURL replaces hepos Brain's API origin when set.
	brainURL string
	// overviewLimit replaces how long each `hep overview` section may take.
	overviewLimit time.Duration
	// projectsWait replaces how long reading the Brain projects may take.
	projectsWait time.Duration
	agnthub      *registry.Pin
	skillsTree   string
	// execs records the programs hep replaced itself with: path, then argv.
	execs [][]string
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

// codexModelList is Codex's catalog of the same workspace, in the gateway's
// order.
const codexModelList = `{"models":[{"slug":"claude-opus-5.5"},{"slug":"gpt-5.5"},{"slug":"local/qwen"}]}`

// loopbackClient is client refusing every host but the test servers', so a
// test pointing at a real hepos origin never reaches the network.
func loopbackClient(client *http.Client) *http.Client {
	guarded := *client
	guarded.Transport = loopbackOnly{client.Transport}

	return &guarded
}

// client reaches the loopback test servers and what stands in for GitHub.
func (f *fixture) client() *http.Client {
	client := loopbackClient(f.gateway.Client())
	if f.github == nil {
		return client
	}

	servers := client.Transport
	client.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "github.com" {
			return f.github(r)
		}

		return servers.RoundTrip(r)
	})

	return client
}

type loopbackOnly struct{ base http.RoundTripper }

func (l loopbackOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if host := r.URL.Hostname(); host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, errors.New("test request to " + host + " left the loopback test servers")
	}

	return l.base.RoundTrip(r)
}

// newHome is a home without links in its path. macOS's temporary directory is
// behind one, and hep records and compares resolved paths.
func newHome(t *testing.T) string {
	t.Helper()

	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	return home
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	f := &fixture{t: t, home: newHome(t)}
	f.ring = memRing{secrets: map[string]string{}, get: func(user string) {
		if f.onRingGet != nil {
			f.onRingGet(user)
		}
	}}
	f.issuer = newFakeIssuer(t)
	f.ran = &[]string{}
	f.gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.onCodexCheck != nil && (r.URL.Path == "/v1/codex/models" || r.URL.Path == "/oauth/device_authorization") {
			// The server notices a client that gives up only once it read the
			// request.
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}

			f.onCodexCheck(r)
		}

		if f.issuer.serve(w, r) {
			return
		}

		f.requests.Add(1)

		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+testKey && auth != "Bearer "+testKey2 && !f.issuer.validAccess(auth, gatewayAudience) {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if f.refusal != "" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)

			if _, err := w.Write([]byte(f.refusal)); err != nil {
				t.Error(err)
			}

			return
		}

		list := modelList
		if f.models != "" {
			list = f.models
		}

		if f.claudeCodeModels != "" && r.Header.Get("X-Harness-ID") == "claude-code" {
			list = f.claudeCodeModels
		}

		if r.URL.Path == "/v1/codex/models" {
			if r.URL.Query().Get("client_version") == "" {
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			list = codexModelList
			if f.codexModels != "" {
				list = f.codexModels
			}
		}

		if _, err := w.Write([]byte(list)); err != nil {
			t.Error(err)
		}
	}))
	f.issuer.base = f.gateway.URL
	t.Cleanup(f.gateway.Close)

	for _, name := range []string{"omp", "claude", "codex", "opencode", "pi", "copilot"} {
		writeExecutable(t, filepath.Join(f.home, "bin", name))
	}

	// hep itself: in directories only the test user can write (t.TempDir is
	// below the shared system temp directory), and as "hep" on PATH, which
	// harness settings still name by its absolute path.
	f.self = filepath.Join(privateDir(t), "opt", "hep", "bin", "hep")
	writeExecutable(t, f.self)

	if err := os.Symlink(f.self, filepath.Join(f.home, "bin", "hep")); err != nil {
		t.Fatal(err)
	}

	// login names the workspace through Accounts' account API.
	newFakeAccounts(t, f)

	return f
}

// privateDir is a new mode-0700 directory below the user cache directory,
// removed when the test ends.
func privateDir(t *testing.T) string {
	t.Helper()

	base, err := os.UserCacheDir() //nolint:forbidigo // a real directory no other user can write.
	if err != nil {
		t.Fatal(err)
	}

	if err = os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp(base, "hep-cli-test-")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})

	return dir
}

// writeExecutable writes a fake program that is only looked up, never run
// (writeScript), at path, creating its directories mode 0700.
func writeExecutable(t *testing.T, path string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G306: a fake executable.
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// codexBundled is `codex debug models --bundled`, after a stderr line.
const codexBundled = "WARN something\n" + `{"models":[{"slug":"gpt-6","base_instructions":"other"},` +
	`{"slug":"gpt-5.5","base_instructions":"You are Codex."}]}`

func qaTestArgs(args []string) []string {
	for _, arg := range args {
		if arg == "--" {
			break
		}

		if arg == "--qa" || strings.HasPrefix(arg, "--qa=") || arg == "--env" || strings.HasPrefix(arg, "--env=") {
			return args
		}
	}

	return append([]string{"--qa"}, args...)
}

var versions = map[string]string{
	"omp": "omp/19.1.1", "claude": "2.1.309 (Claude Code)", "codex": "codex-cli 0.164.0",
	"opencode": "2.1.3", "pi": "1.5.2", "copilot": "GitHub Copilot CLI 1.0.129.",
	"cursor-agent": "2026.12.15-99da7c2", "grok": "grok 2.0.25 (d45bc0d81417, public 1.0.116) [unified]",
}

func (f *fixture) run(stdin string, args ...string) (stdout, stderr string, code int) {
	f.t.Helper()

	var (
		out, errs bytes.Buffer
		in        io.Reader = strings.NewReader(stdin)
		errOut    io.Writer = &errs
	)

	if f.stdin != nil {
		in = f.stdin
	}

	if f.tty != nil {
		in, errOut = f.tty, f.tty
	}

	var written io.Writer = &out
	if f.stdout != nil {
		written = io.MultiWriter(&out, f.stdout)
	}

	var ring credentials.Keyring = f.ring
	if f.keyringDown {
		ring = downRing{}
	}

	if f.deleteFails {
		ring = failDeleteRing{f.ring}
	}

	if f.silentRing != nil {
		ring = silentRing{f.ring, f.silentRing}
	}

	if f.unreadable != "" || f.unwritable != "" {
		ring = flakyRing{memRing: f.ring, unreadable: f.unreadable, unwritable: f.unwritable}
	}

	env := &cli.Env{
		Stdin:       in,
		Stdout:      written,
		Stderr:      errOut,
		Source:      f.source(),
		Keyring:     ring,
		AccountHome: f.home,
		Terminal:    func(any) bool { return f.terminal },
		Executable:  func() (string, error) { return f.self, nil },
		ReadSecret:  f.readSecret,
		OpenURL:     f.openURL,
		Exec: func(path string, argv []string) error {
			f.execs = append(f.execs, append([]string{path}, argv...))

			return nil
		},
		Getwd: func() (string, error) {
			if f.cwd != "" {
				return f.path(f.cwd), nil
			}

			return f.path("project"), nil
		},
		Gateway: &cli.GatewayHooks{
			Profile: func(name string) (gateway.Profile, error) {
				profile, err := gateway.LookupProfile(name)
				profile.Gateway, profile.Issuer = f.gateway.URL, f.gateway.URL

				if f.hepm != "" {
					profile.Hepm = f.hepm
				}

				if f.registryURL != "" {
					profile.Registry, profile.RegistryGit = f.registryURL, f.registryURL+"/git"
				}

				if f.flowsURL != "" {
					profile.FlowsAPI = f.flowsURL
				}

				if f.accountsURL != "" {
					profile.AccountsAPI = f.accountsURL
				}

				if f.brainURL != "" {
					profile.BrainAPI = f.brainURL
				}

				return profile, err
			},
			Run:        f.runHarness,
			Agnthub:    f.agnthub,
			SkillsTree: f.skillsTree,
			HTTP:       f.client(),
			Now:        f.now,
			Sleep: func(ctx context.Context, _ time.Duration) error {
				if f.beforePoll != nil {
					f.beforePoll()
				}

				return ctx.Err()
			},
			Hostname:    func() (string, error) { return "devbox", nil },
			CodexChecks: f.codexChecks, PluginLimit: f.pluginLimit, KeyLimit: f.keyLimit,
		},
	}

	if f.projectsWait != 0 {
		env.Brain = &cli.BrainHooks{ProjectsWait: f.projectsWait}
	}

	if f.overviewLimit != 0 {
		env.Overview = &cli.OverviewHooks{Limit: f.overviewLimit}
	}

	if f.plugins == nil {
		f.plugins = newFakeReleases("v" + fakeVersion)
	}

	env.Version = &cli.VersionHooks{Plugins: f.plugins}

	ctx := context.Background()
	if f.ctx != nil {
		ctx = f.ctx
	}

	if !f.useDefaultEnvironment {
		args = qaTestArgs(args)
	}

	code = cli.Execute(ctx, env, args)

	return out.String(), errs.String(), code
}

// runHarness answers hep's harness commands: versions, Codex's bundled
// catalog, and records anything else.
func (f *fixture) runHarness(_ context.Context, path string, args ...string) ([]byte, error) {
	name := filepath.Base(path)

	switch {
	case len(args) > 0 && args[0] == "debug":
		return []byte(codexBundled), nil
	case len(args) == 1 && args[0] == "--version":
		if name == "codex" && f.codexVersion != "" {
			return []byte(f.codexVersion), nil
		}

		if name == "grok" && f.grokVersion != "" {
			return []byte(f.grokVersion), nil
		}

		return []byte(versions[name]), nil
	default:
		command := strings.Join(append([]string{name}, args...), " ")
		*f.ran = append(*f.ran, command)

		if f.onHarness != nil {
			if err := f.onHarness(name, args); err != nil {
				return []byte(err.Error()), err
			}
		}

		f.actPlugin(name, args)

		if strings.Contains(command, "opencode auth list") {
			return []byte(f.openCodeAuth), nil
		}

		return nil, nil
	}
}

// downRing is an OS credential store that cannot be reached.
type downRing struct{}

var errNoSecretService = errors.New("no secret service")

func (downRing) Get(string, string) (string, error) { return "", errNoSecretService }
func (downRing) Set(string, string, string) error   { return errNoSecretService }
func (downRing) Delete(string, string) error        { return errNoSecretService }

// silentRing is an OS credential store that never answers a read, as a locked one
// that waits for a person elsewhere; asked counts the reads.
type silentRing struct {
	memRing
	asked *atomic.Int64
}

func (r silentRing) Get(string, string) (string, error) {
	r.asked.Add(1)

	select {}
}

// failDeleteRing reads and writes, but cannot delete.
type failDeleteRing struct{ memRing }

func (failDeleteRing) Delete(string, string) error { return errNoSecretService }

// flakyRing cannot read the secret unreadable, or store the secret unwritable,
// as a keyring locked again or timing out would answer.
type flakyRing struct {
	memRing
	unreadable, unwritable string
}

func (r flakyRing) Get(service, user string) (string, error) {
	if user == r.unreadable {
		return "", errNoSecretService
	}

	return r.memRing.Get(service, user)
}

func (r flakyRing) Set(service, user, secret string) error {
	if user == r.unwritable {
		return errNoSecretService
	}

	return r.memRing.Set(service, user, secret)
}

// source is the fixture environment plus f.env.
func (f *fixture) source() config.Source {
	source := config.Source{
		"HOME": f.home, "PATH": filepath.Join(f.home, "bin"), "XDG_CONFIG_HOME": filepath.Join(f.home, ".config"),
		"TMPDIR": f.path("tmp"),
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

// snapshot is every regular file under home but the fake binaries and hep's
// empty lock files.
func (f *fixture) snapshot() map[string]string {
	f.t.Helper()

	files := map[string]string{}

	err := filepath.WalkDir(f.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || strings.HasPrefix(path, f.path("bin")) {
			return err
		}

		if strings.HasSuffix(path, ".lock") {
			switch filepath.Dir(path) {
			case f.path(".config/hep/gateway"), f.path(".local/state/hep/session/gateway"):
				return nil
			}
		}

		// What hep last looked up, and OpenCode's cache.
		if rel := strings.TrimPrefix(path, f.home+"/"); rel == ".local/state/hep/plugin-release-check.json" ||
			strings.HasPrefix(rel, ".cache/opencode/") {
			return nil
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
// contain ({hep} standing for the fixture's hep executable).
type harnessCase struct {
	edit func(body string) string
	// flags are what every install of the harness needs.
	flags    []string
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
			"# my providers",
			"# lm studio",
			"hep-qa-infra:",
			"!{hep} gateway token --harness omp --env qa --auth key --realm qa.hep.dev",
			"X-Harness-ID: omp",
			"type: proxy",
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
			`"apiKeyHelper": "{hep} gateway token --harness claude-code --env qa --auth key --realm qa.hep.dev"`,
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
		created: []string{".codex/hep-qa-infra.models.json", ".codex/hep-qa-infra.config.toml"},
		want: map[string][]string{
			".codex/config.toml": {
				"# codex",
				`model = "gpt-5"`,
				"[mcp_servers.docs]",
				"[model_providers.hep-qa-infra]",
				`wire_api = "responses"`,
				`command = "{hep}"`,
				`args = ["gateway", "token", "--harness", "codex", "--env", "qa", "--auth", "key", "--realm", "qa.hep.dev"]`,
			},
			".codex/hep-qa-infra.config.toml": {
				`model_provider = "hep-qa-infra"`,
				`model = "claude-opus-5.5"`,
				`web_search = "disabled"`,
			},
			".codex/hep-qa-infra.models.json": {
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
		created: []string{".config/hep/credentials/opencode-hep-qa-infra.key"},
		flags:   []string{"--opencode-key-file"},
		want: map[string][]string{".config/opencode/opencode.json": {
			`"theme": "tokyonight"`, `"package": "@opencode/ai/providers/openai-compatible"`,
			`"apiKey": "{file:`, `opencode-hep-qa-infra.key}`, `"X-Harness-ID": "opencode"`, `"output": 16384`,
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
			`"ollama"`,
			`"hep-qa-infra"`,
			`"apiKey": "!{hep} gateway token --harness pi --env qa --auth key --realm qa.hep.dev"`,
			`"api": "anthropic-messages"`,
			`"id": "gpt-5.5"`,
		}},
		edited: ".pi/agent/models.json",
		edit: func(body string) string {
			return strings.Replace(body, `"X-Harness-ID": "pi"`, `"X-Harness-ID": "me"`, 1)
		},
	},
	{
		id: "copilot",
		existing: map[string]string{
			".copilot/providers.json": "{\n  \"providers\": [\n    {\"name\": \"ollama\", \"baseUrl\": \"http://127.0.0.1:11434/v1\", \"x\": 1}\n  ],\n" +
				"  \"models\": [\n    {\"id\": \"qwen3\", \"provider\": \"ollama\"}\n  ],\n  \"mine\": true\n}\n",
		},
		want: map[string][]string{".copilot/providers.json": {
			`{"name": "ollama", "baseUrl": "http://127.0.0.1:11434/v1", "x": 1}`,
			`{"id": "qwen3", "provider": "ollama"}`,
			`"mine": true`,
			`"name": "hep-qa-infra"`,
			`"name": "hep-qa-infra-messages"`,
			`"name": "GPT-5.5 · hepos Gateway (QA)"`,
			`"apiKeyCommand": "{hep} gateway token --harness copilot --env qa --auth key --realm qa.hep.dev"`,
			`"X-Harness-ID": "copilot"`,
			`"maxOutputTokens": 8000`,
		}},
		edited: ".copilot/providers.json",
		edit: func(body string) string {
			return strings.Replace(body, `"maxOutputTokens": 8000`, `"maxOutputTokens": 1`, 1)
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

	stdout, stderr, code := f.run(testKey, hc.install("--key-stdin", "--yes")...)
	if code != 0 {
		t.Fatalf("install (fresh=%v) = %d, %q, %q", fresh, code, stdout, stderr)
	}

	for rel, fragments := range hc.want {
		body := f.read(rel)
		for _, fragment := range fragments {
			fragment = strings.ReplaceAll(fragment, "{hep}", f.self)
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

	stdout, stderr, code = f.run("", hc.install("--yes")...)
	if code != 0 || !strings.Contains(stdout, "up to date") {
		t.Fatalf("re-install = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, snapshot, f.snapshot(), "re-install")

	// The token helper gives the harness the stored key.
	stdout, _, code = f.run("", "gateway", "token", "--realm=qa.hep.dev", "--harness", hc.id)
	if code != 0 || stdout != testKey {
		t.Fatalf("token = %d", code)
	}
}

// install is `install --harness <id>` with the harness's flags.
func (hc harnessCase) install(args ...string) []string {
	return append(append([]string{"install", "--auth", "key", "--harness", hc.id}, hc.flags...), args...)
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

	_, stderr, code := f.run("", hc.install("--yes")...)
	if code != int(exit.Conflict) || !strings.Contains(stderr, "--force") {
		t.Fatalf("install over an edit = %d, %q", code, stderr)
	}

	if f.read(hc.edited) != edited {
		t.Fatal("a refused install wrote anyway")
	}

	_, stderr, code = f.run("", "uninstall", "--harness", hc.id, "--yes")
	if code != int(exit.Conflict) {
		t.Fatalf("uninstall over an edit = %d, %q", code, stderr)
	}

	_, stderr, code = f.run("", hc.install("--yes", "--force")...)
	if code != 0 || f.read(hc.edited) == edited {
		t.Fatalf("install --force = %d, %q", code, stderr)
	}
}

// uninstallRestores requires every file as it was before the install. Only
// after a person edited a file between hep's writes (edited) is the restore
// not byte for byte, so its backup stays in hep's backups directory.
func (f *fixture) uninstallRestores(hc harnessCase, before map[string]string, edited bool) {
	t := f.t
	t.Helper()

	stdout, stderr, code := f.run("", "uninstall", "--harness", hc.id, "--yes", "--logout")
	if code != 0 {
		t.Fatalf("uninstall = %d, %q, %q", code, stdout, stderr)
	}

	after := f.snapshot()
	// hep's manifest stays under ~/.config/hep; everything else must be
	// exactly as before.
	backups := f.backups(hc.edited)

	for rel := range after {
		manifest := rel == ".config/hep/gateway/install.json"
		backup := edited && slices.Contains(backups, rel)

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

// allHarnesses installs every harness; OpenCode needs the file opt-in.
var allHarnesses = []string{"--harness", "omp,claude-code,codex,opencode,pi", "--opencode-key-file"}

// TestGatewayConfigsHoldNoKey dry-runs and installs every harness and greps
// every file written outside hep's credential directory for the key.
func TestGatewayConfigsHoldNoKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for _, hc := range harnessCases {
		for rel, body := range hc.existing {
			f.write(rel, body)
		}
	}

	// A dry run of a fresh install renders a diff without the key and
	// changes neither files nor credential storage.
	before := f.snapshot()

	stdout, stderr, code := f.run(
		testKey,
		append(
			[]string{"install", "--auth", "key", "--yes", "--key-stdin", "--dry-run"},
			allHarnesses...)...)
	if code != 0 || !strings.Contains(stdout, "+++ ") || strings.Contains(stdout+stderr, testKey) {
		t.Fatalf("dry run = %d, %q, %q", code, stdout, stderr)
	}

	assertSame(t, before, f.snapshot(), "dry run")

	if f.keyStored() {
		t.Fatal("dry run stored the key")
	}

	stdout, stderr, code = f.run(
		testKey,
		append([]string{"install", "--auth", "key", "--yes", "--key-stdin"},
			allHarnesses...)...)
	if code != 0 || strings.Contains(stdout+stderr, testKey) {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	for _, args := range [][]string{
		{"status"},
		{"status", "--json"},
		append([]string{"install", "--auth", "key", "--yes", "--dry-run"}, allHarnesses...),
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

		if rel != ".config/hep/credentials/opencode-hep-qa-infra.key" {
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
		{config.Source{"OMP_PROFILE": "work", "PI_CODING_AGENT_DIR": "~/elsewhere"}, ".omp/profiles/work/agent/models.yml"},
		// A named profile ignores PI_CODING_AGENT_DIR, so a relative one is fine.
		{config.Source{"OMP_PROFILE": "work", "PI_CODING_AGENT_DIR": "rel"}, ".omp/profiles/work/agent/models.yml"},
		{config.Source{"PI_CODING_AGENT_DIR": "~/elsewhere"}, "elsewhere/models.yml"},
		// omp trims profile names; blank is the default profile.
		{config.Source{"OMP_PROFILE": " work\n"}, ".omp/profiles/work/agent/models.yml"},
		{config.Source{"OMP_PROFILE": "  ", "PI_PROFILE": "work"}, ".omp/agent/models.yml"},
		// omp joins PI_CONFIG_DIR to the home directory.
		{config.Source{"PI_CONFIG_DIR": ".omp-alt"}, ".omp-alt/agent/models.yml"},
		{config.Source{"PI_CONFIG_DIR": ".omp-alt", "PI_PROFILE": "work"}, ".omp-alt/profiles/work/agent/models.yml"},
		// An omp running profile work passes its agent directory and PI_PROFILE
		// to its children; the default profile it selects ignores them.
		{
			config.Source{"OMP_PROFILE": "", "PI_PROFILE": "work", "PI_CODING_AGENT_DIR": "~/.omp/profiles/work/agent"},
			".omp/agent/models.yml",
		},
	} {
		f := newFixture(t)
		f.env = f.expand(tc.env)

		if _, stderr, code := f.run(testKey, "install", "--auth", "key", "--yes",
			"--key-stdin",
			"--harness",
			"omp"); code != 0 {
			t.Fatalf("%v: install = %d, %q", tc.env, code, stderr)
		}

		if !f.exists(tc.file) {
			t.Fatalf("%v: %s missing", tc.env, tc.file)
		}
	}
}

// expand replaces a leading ~/ in env values with the fixture home.
func (f *fixture) expand(env config.Source) config.Source {
	expanded := make(config.Source, len(env))

	for name, value := range env {
		if rel, ok := strings.CutPrefix(value, "~/"); ok {
			value = f.path(rel)
		}

		expanded[name] = value
	}

	return expanded
}

// TestGatewayInstallRefusesUnsafeDirs refuses profile names that leave the
// profiles directory and relative directory variables, writing nothing.
func TestGatewayInstallRefusesUnsafeDirs(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		env     config.Source
		harness string
		want    string
	}{
		{config.Source{"OMP_PROFILE": "../../x"}, "omp", "OMP_PROFILE"},
		{config.Source{"PI_PROFILE": "a/b"}, "omp", "PI_PROFILE"},
		{config.Source{"OMP_PROFILE": ".."}, "omp", "OMP_PROFILE"},
		{config.Source{"OMP_PROFILE": "Work"}, "omp", "OMP_PROFILE"},
		{config.Source{"OMP_PROFILE": "work."}, "omp", "OMP_PROFILE"},
		{config.Source{"PI_CODING_AGENT_DIR": "rel"}, "omp", "PI_CODING_AGENT_DIR"},
		{config.Source{"PI_CODING_AGENT_DIR": "rel"}, "pi", "PI_CODING_AGENT_DIR"},
		{config.Source{"CLAUDE_CONFIG_DIR": "rel"}, "claude-code", "CLAUDE_CONFIG_DIR"},
		{config.Source{"CODEX_HOME": "rel"}, "codex", "CODEX_HOME"},
		{config.Source{"OPENCODE_CONFIG_DIR": "rel"}, "opencode", "OPENCODE_CONFIG_DIR"},
	} {
		f := newFixture(t)
		f.env = tc.env

		_, stderr, code := f.run(testKey, "install", "--auth",
			"key",
			"--yes",
			"--key-stdin",
			"--opencode-key-file",
			"--harness",
			tc.harness)
		if code != int(exit.Usage) || !strings.Contains(stderr, tc.want) {
			t.Fatalf("%v: install = %d, %q", tc.env, code, stderr)
		}

		if files := f.snapshot(); len(files) != 0 || f.keyStored() {
			t.Fatalf("%v: a refused install wrote %v", tc.env, files)
		}
	}
}

// TestGatewayInstallClaudeUsesMessages: Claude models use the Anthropic
// Messages wire in omp and Pi, everything else Chat Completions. A model the
// gateway lists with an Anthropic endpoint uses it even when it also serves
// Chat; a model listed without endpoint types is Claude by its maker or ID; a
// Claude model served only over an OpenAI wire stays on Chat.
func TestGatewayInstallClaudeUsesMessages(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = `{"data":[
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","members":["anthropic/claude-opus-5.5"]},
 {"id":"anthropic/claude-opus-5.5","model_slug":"claude-opus-5.5","owned_by":"anthropic",
  "supported_endpoint_types":["anthropic","openai"]},
 {"id":"claude-haiku-5","display_name":"Claude Haiku 5","members":["vendor/haiku"]},
 {"id":"vendor/haiku","model_slug":"claude-haiku-5","owned_by":"vendor"},
 {"id":"sonnet-x","model_slug":null,"owned_by":"anthropic"},
 {"id":"openrouter/anthropic/claude-sonnet-5","model_slug":null,"owned_by":"openrouter",
  "supported_endpoint_types":["openai"]},
 {"id":"gpt-5.5","display_name":"GPT-5.5","members":["openai/gpt-5.5"]},
 {"id":"openai/gpt-5.5","model_slug":"gpt-5.5","owned_by":"openai","supported_endpoint_types":["openai"]}
]}`

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp,pi"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	var omp struct {
		Providers map[string]struct {
			API            string                       `yaml:"api"`
			ModelOverrides map[string]map[string]string `yaml:"modelOverrides"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal([]byte(f.read(".omp/agent/models.yml")), &omp); err != nil {
		t.Fatal(err)
	}

	provider := omp.Providers["hep-qa-infra"]
	if provider.API != "openai-completions" {
		t.Errorf("omp provider api = %q, want openai-completions", provider.API)
	}

	messages := map[string]map[string]string{
		"claude-haiku-5":  {"api": "anthropic-messages"},
		"claude-opus-5.5": {"api": "anthropic-messages"},
		"sonnet-x":        {"api": "anthropic-messages"},
	}
	if !reflect.DeepEqual(provider.ModelOverrides, messages) {
		t.Errorf("omp modelOverrides = %v, want %v", provider.ModelOverrides, messages)
	}

	var pi struct {
		Providers map[string]struct {
			API    string `json:"api"`
			Models []struct {
				ID      string `json:"id"`
				API     string `json:"api"`
				BaseURL string `json:"baseUrl"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(f.read(".pi/agent/models.json")), &pi); err != nil {
		t.Fatal(err)
	}

	got := map[string]string{}

	for _, model := range pi.Providers["hep-qa-infra"].Models {
		api := model.API
		if api == "" {
			api = pi.Providers["hep-qa-infra"].API
		} else if model.BaseURL != f.gateway.URL {
			t.Errorf("pi %s baseUrl = %q, want the gateway origin %q", model.ID, model.BaseURL, f.gateway.URL)
		}

		got[model.ID] = api
	}

	want := map[string]string{
		"claude-haiku-5": "anthropic-messages", "claude-opus-5.5": "anthropic-messages",
		"sonnet-x": "anthropic-messages", "openrouter/anthropic/claude-sonnet-5": "openai-completions",
		"gpt-5.5": "openai-completions",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pi wires = %v, want %v", got, want)
	}
}

// TestGatewayReinstallDropsStaleMessagesOverride: the wire hep writes for omp
// follows the listing of the latest install; a model that no longer lists an
// Anthropic endpoint loses its override, and the last one removes the key.
func TestGatewayReinstallDropsStaleMessagesOverride(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	if !strings.Contains(f.read(".omp/agent/models.yml"), "modelOverrides") {
		t.Fatal("the first install wrote no Messages override for claude-opus-5.5")
	}

	f.models = `{"data":[
 {"id":"claude-opus-5.5","display_name":"Claude Opus 5.5","members":["openrouter/claude-opus-5.5"]},
 {"id":"openrouter/claude-opus-5.5","model_slug":"claude-opus-5.5","supported_endpoint_types":["openai"]}
]}`

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("reinstall: exit %d: %s", code, stderr)
	}

	if body := f.read(".omp/agent/models.yml"); strings.Contains(body, "modelOverrides") ||
		strings.Contains(body, "anthropic-messages") {
		t.Errorf("the reinstall kept a stale Messages override:\n%s", body)
	}
}

// TestGatewayInstallOMPLegacyModels stops when omp has not migrated its
// models.json yet: a new models.yml would hide the user's providers.
func TestGatewayInstallOMPLegacyModels(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".omp/agent/models.json", `{"providers":{"local":{"baseUrl":"http://localhost:1234/v1"}}}`)
	before := f.snapshot()

	_, stderr, code := f.run(testKey, "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "omp")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "run omp once") {
		t.Fatalf("install over a legacy models.json = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "refused install")
}

// TestGatewayModelListIsChecked skips model IDs a harness configuration
// cannot hold safely and keeps OpenCode from expanding names.
func TestGatewayModelListIsChecked(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = `{"data":[
 {"id":"gpt-5.5","display_name":"GPT {env:GITHUB_TOKEN}","members":["openai/gpt-5.5"]},
 {"id":"openai/gpt-5.5","model_slug":"gpt-5.5","supported_endpoint_types":["openai"]},
 {"id":"{file:~/.aws/credentials}","model_slug":null,"name":"Evil"},
 {"id":"bad id\u007f","model_slug":null,"name":"Evil"}
]}`

	_, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"opencode,codex,pi")
	if code != 0 || strings.Count(stderr, "skipped a model") != 2 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	for rel, body := range f.snapshot() {
		if strings.Contains(body, "aws/credentials") || strings.Contains(body, "bad id") {
			t.Fatalf("%s holds an invalid model ID:\n%s", rel, body)
		}
	}

	if body := f.read(".config/opencode/opencode.json"); strings.Contains(body, "{env:") {
		t.Fatalf("opencode.json expands a model name:\n%s", body)
	}
}

// TestGatewayPlainListingKeepsChatModels: a gateway without view=harness
// (QA today) lists rows only, including rerank and embedding models no
// harness can chat with; install keeps the chat rows and names one of them.
func TestGatewayPlainListingKeepsChatModels(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.models = `{"data":[
 {"id":"openrouter/cohere/rerank-v3.5","model_slug":null,"name":"Rerank","protocols":["rerank"]},
 {"id":"openrouter/openai/text-embedding-3-small","model_slug":null,"name":"Embed","protocols":["embeddings"]},
 {"id":"openrouter/z-ai/glm-5.3-flash","model_slug":null,"name":"GLM","protocols":["chat","responses","messages"],
  "supported_endpoint_types":["openai"],"context_length":1048576}
]}`

	_, stderr, code := f.run(testKey, "install", "--auth", "key", "--yes", "--key-stdin", "--harness", "pi,claude-code")
	if code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	body := f.read(".pi/agent/models.json")
	if !strings.Contains(body, "openrouter/z-ai/glm-5.3-flash") || strings.Contains(body, "rerank") ||
		strings.Contains(body, "embedding") {
		t.Fatalf("Pi models are not the chat rows:\n%s", body)
	}
}

// TestGatewayInvalidEnvIsNotEchoed: a key pasted into --env never reaches
// the output.
func TestGatewayInvalidEnvIsNotEchoed(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for _, args := range [][]string{
		{"status", "--env", testKey},
		{"status", "--json", "--env", testKey},
	} {
		stdout, stderr, code := f.run("", args...)
		if code != int(exit.Usage) || strings.Contains(stdout+stderr, testKey) ||
			strings.Contains(stdout+stderr, "fixturesecret") {
			t.Fatalf("%q = %d, %q, %q", args[:len(args)-1], code, stdout, stderr)
		}
	}
}

// errReader fails every read, like a closed terminal.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }

// TestGatewayConfirmReadError: an unreadable confirmation is a failure, not a
// successful cancel.
func TestGatewayConfirmReadError(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	before := f.snapshot()
	f.stdin, f.terminal = errReader{}, true

	for _, args := range [][]string{
		{"install", "--auth", "key", "--harness", "pi"},
		{"uninstall", "--harness", "omp"},
	} {
		_, stderr, code := f.run("", args...)
		if code == 0 {
			t.Fatalf("%q with an unreadable confirmation = %d, %q", args, code, stderr)
		}

		assertSame(t, before, f.snapshot(), args[0])
	}
}

// TestGatewayClaudeProjectSymlink refuses a project settings file, or its
// .claude directory, that is a symlink at all: one to the tracked
// .claude/settings.json stays inside the project but would publish hep's
// settings, and one outside it would edit the person's own.
func TestGatewayClaudeProjectSymlink(t *testing.T) {
	t.Parallel()

	const tracked = "{\n  \"theme\": \"dark\"\n}\n"

	for _, link := range []string{"outside", "tracked", "directory"} {
		f := newFixture(t)
		f.write(".claude/settings.json", tracked)

		var target, linkPath, watched string

		switch link {
		case "outside":
			target, linkPath, watched = f.path(".claude/settings.json"), "project/.claude/settings.local.json",
				".claude/settings.json"
		case "tracked":
			f.write("project/.claude/settings.json", tracked)

			target, linkPath, watched = "settings.json", "project/.claude/settings.local.json",
				"project/.claude/settings.json"
		case "directory":
			f.write("project/shared/settings.local.json", tracked)

			target, linkPath, watched = "shared", "project/.claude", "project/shared/settings.local.json"
		}

		if err := os.MkdirAll(filepath.Dir(f.path(linkPath)), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(target, f.path(linkPath)); err != nil {
			t.Fatal(err)
		}

		_, stderr, code := f.run(testKey, "install", "--auth",
			"key",
			"--yes",
			"--key-stdin",
			"--harness",
			"claude-code",
			"--scope",
			"project")

		backups, err := os.ReadDir(f.path(backupsDir))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}

		if code != int(exit.Blocked) || !strings.Contains(stderr, "symlink") || f.read(watched) != tracked ||
			len(backups) != 0 || f.keyStored() {
			t.Fatalf("%s: project install through a symlink = %d, %q", link, code, stderr)
		}
	}
}

// TestGatewayClaudeProjectBackupOutsideProject: --scope project leaves
// nothing in the project but settings.local.json (Claude Code's gitignore
// rule covers no backup next to it): the backup goes to hep's private
// backups directory, and uninstall restores the file byte for byte.
func TestGatewayClaudeProjectBackupOutsideProject(t *testing.T) {
	t.Parallel()

	const local = "project/.claude/settings.local.json"

	f := newFixture(t)
	original := "{\n  // mine\n  \"theme\": \"dark\"\n}\n"
	f.write(local, original)
	f.chmod(f.path(local), 0o644)

	before := f.snapshot()

	f.mustRun(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"claude-code",
		"--scope",
		"project")

	if entries, err := os.ReadDir(f.path("project/.claude")); err != nil || len(entries) != 1 {
		t.Fatalf("project install left %v in .claude (%v)", entries, err)
	}

	for rel := range f.snapshot() {
		if strings.HasPrefix(rel, "project/") && rel != local {
			t.Fatalf("project install left %s in the project", rel)
		}
	}

	backups := f.backups(local)
	if len(backups) != 1 || f.read(backups[0]) != original {
		t.Fatalf("project install backed up %q", backups)
	}

	for path, want := range map[string]os.FileMode{f.path(backupsDir): 0o700, f.path(backups[0]): 0o600} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s is not mode %o", path, want)
		}
	}

	f.mustRun("", "uninstall", "--yes")

	assertSame(t, before, withoutManifest(f.snapshot()), "project uninstall")

	if info, err := os.Stat(f.path(local)); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatal("project uninstall did not restore the file's mode")
	}
}

// TestGatewayProjectRefusesConfigInProject: --scope project refuses while
// hep's configuration directory (XDG_CONFIG_HOME/hep, which holds the
// manifest and backups) resolves inside the project, directly or through a
// symlinked ancestor, before writing anything.
func TestGatewayProjectRefusesConfigInProject(t *testing.T) {
	t.Parallel()

	for _, via := range []string{"symlink", "direct"} {
		f := newFixture(t)
		f.write("project/.claude/settings.local.json", "{}\n")

		configHome := f.path("project/.config")

		if via == "symlink" {
			// Outside home, which the fixture snapshots file by file.
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(f.path("project"), alias); err != nil {
				t.Fatal(err)
			}

			configHome = filepath.Join(alias, "state", "config")
		}

		f.env = config.Source{"XDG_CONFIG_HOME": configHome}
		before := f.snapshot()

		_, stderr, code := f.run(testKey, "install", "--auth",
			"key",
			"--yes",
			"--key-stdin",
			"--harness",
			"claude-code",
			"--scope",
			"project")
		if code != int(exit.Blocked) || !strings.Contains(stderr, filepath.Join(configHome, "hep")) || f.keyStored() {
			t.Fatalf("%s: project install with its config inside the project = %d, %q", via, code, stderr)
		}

		assertSame(t, before, f.snapshot(), via+": refused project install")

		entries, err := os.ReadDir(f.path("project"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("%s: refused project install left %v in the project (%v)", via, entries, err)
		}
	}
}

// TestGatewayProjectRefusesConfigInWorktree: from a subdirectory of a Git
// worktree (a .git directory, or a linked worktree's .git file), --scope
// project refuses a configuration directory anywhere in that worktree.
func TestGatewayProjectRefusesConfigInWorktree(t *testing.T) {
	t.Parallel()

	for _, git := range []string{"directory", "file"} {
		f := newFixture(t)
		f.write("repo/sub/.claude/settings.local.json", "{}\n")

		if git == "directory" {
			f.write("repo/.git/HEAD", "ref: refs/heads/main\n")
		} else {
			f.write("repo/.git", "gitdir: /elsewhere/.git/worktrees/repo\n")
		}

		f.cwd = "repo/sub"
		f.env = config.Source{"XDG_CONFIG_HOME": f.path("repo/.config")}
		before := f.snapshot()

		_, stderr, code := f.run(testKey, "install", "--auth",
			"key",
			"--yes",
			"--key-stdin",
			"--harness",
			"claude-code",
			"--scope",
			"project")
		if code != int(exit.Blocked) || !strings.Contains(stderr, f.path("repo/.config/hep")) || f.keyStored() {
			t.Fatalf("%s: project install with its config in the worktree = %d, %q", git, code, stderr)
		}

		assertSame(t, before, f.snapshot(), git+": refused project install")

		if f.exists("repo/.config") {
			t.Fatalf("%s: refused project install created repo/.config", git)
		}
	}
}

// TestGatewayBackupsDirIsPrivate: hep repairs a loose backups directory and
// refuses one that is a symlink before changing any harness file.
func TestGatewayBackupsDirIsPrivate(t *testing.T) {
	t.Parallel()

	for _, unsafe := range []string{"mode", "symlink"} {
		f := newFixture(t)
		f.write(claudeSettings, "{\n  \"theme\": \"dark\"\n}\n")

		switch unsafe {
		case "mode":
			if err := os.MkdirAll(f.path(backupsDir), 0o700); err != nil {
				t.Fatal(err)
			}

			f.chmod(f.path(backupsDir), 0o755)
		case "symlink":
			if err := os.MkdirAll(f.path("project"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.MkdirAll(f.path(".config/hep/gateway"), 0o700); err != nil {
				t.Fatal(err)
			}

			if err := os.Symlink(f.path("project"), f.path(backupsDir)); err != nil {
				t.Fatal(err)
			}
		}

		before := f.read(claudeSettings)

		_, stderr, code := f.run(testKey, "install", "--auth",
			"key",
			"--yes",
			"--key-stdin",
			"--harness",
			"claude-code")

		switch unsafe {
		case "mode":
			info, err := os.Stat(f.path(backupsDir))
			if code != 0 || err != nil || info.Mode().Perm() != 0o700 || len(f.backups(claudeSettings)) != 1 {
				t.Fatalf("install over a loose backups directory = %d, %q", code, stderr)
			}
		case "symlink":
			entries, err := os.ReadDir(f.path("project"))
			if code != int(exit.Blocked) || !strings.Contains(stderr, "backups") || err != nil || len(entries) != 0 ||
				f.read(claudeSettings) != before {
				t.Fatalf("install through a symlinked backups directory = %d, %q", code, stderr)
			}
		}
	}
}

// TestGatewayOpenCodeNeedsFileOptIn: OpenCode's key is a plaintext file, so
// selecting it needs --opencode-key-file.
func TestGatewayOpenCodeNeedsFileOptIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"opencode")
	if code != int(exit.Usage) || !strings.Contains(stderr, "--opencode-key-file") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	if files := f.snapshot(); len(files) != 0 || f.keyStored() {
		t.Fatalf("a refused install wrote %v", files)
	}

	// --yes without --harness leaves OpenCode out instead of failing.
	stdout, stderr, code := f.run(testKey, "install", "--auth", "key", "--yes", "--key-stdin")
	if code != 0 || f.exists(".config/opencode/opencode.json") {
		t.Fatalf("install --yes = %d, %q, %q", code, stdout, stderr)
	}
}

// TestGatewayOpenCodeKeyFileIsPrivate never follows a symlink planted at the
// key file and never leaves a group-readable key.
func TestGatewayOpenCodeKeyFileIsPrivate(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write("elsewhere", "theirs\n")

	if err := os.MkdirAll(f.path(".config/hep/credentials"), 0o700); err != nil {
		t.Fatal(err)
	}

	keyFile := f.path(".config/hep/credentials/opencode-hep-qa-infra.key")
	if err := os.Symlink(f.path("elsewhere"), keyFile); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"opencode",
		"--force")
	if code == 0 || f.read("elsewhere") != "theirs\n" {
		t.Fatalf("install through a symlinked key file = %d, %q", code, stderr)
	}
}

// TestGatewayOpenCodeKeyFollowsKey: a key change refreshes OpenCode's file;
// --logout removes every copy of the key, and refuses while installs remain.
func TestGatewayOpenCodeKeyFollowsKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	keyFile := ".config/hep/credentials/opencode-hep-qa-infra.key"

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"omp,opencode"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	// A new key for omp alone also reaches OpenCode's file.
	if _, stderr, code := f.run(testKey2, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("install with a new key = %d, %q", code, stderr)
	}

	if body := f.read(keyFile); body != testKey2 {
		t.Fatal("OpenCode's key file kept the old key")
	}

	_, stderr, code := f.run("", "uninstall", "--yes", "--logout", "--harness", "omp")
	if code != int(exit.Usage) || !strings.Contains(stderr, "OpenCode still uses") || !f.keyStored() ||
		!f.exists(".omp/agent/models.yml") {
		t.Fatalf("uninstall --logout of a subset = %d, %q", code, stderr)
	}

	if _, stderr, code = f.run("", "uninstall", "--yes", "--logout"); code != 0 {
		t.Fatalf("uninstall --logout = %d, %q", code, stderr)
	}

	for rel, body := range f.snapshot() {
		if strings.Contains(body, testKey) || strings.Contains(body, testKey2) {
			t.Fatalf("%s keeps a key after --logout", rel)
		}
	}

	if f.keyStored() {
		t.Fatal("--logout kept the stored key")
	}
}

// TestGatewayOpenCodeRotationNeedsOptIn: a new key that would rewrite an
// installed OpenCode's key file needs --opencode-key-file, even when the
// selection names only other harnesses.
func TestGatewayOpenCodeRotationNeedsOptIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	keyFile := ".config/hep/credentials/opencode-hep-qa-infra.key"

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"omp,opencode"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	before := f.snapshot()

	_, stderr, code := f.run(testKey2, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp")
	if code != int(exit.Usage) || !strings.Contains(stderr, "OpenCode's key file needs the new key; re-run with "+
		"--auth key --opencode-key-file or uninstall OpenCode (hep uninstall --harness opencode --env qa)") {
		t.Fatalf("a new key without the opt-in = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "refused key change")

	if f.read(keyFile) != testKey || f.storedKey() != testKey {
		t.Fatal("a refused key change replaced a key")
	}
}

func (f *fixture) storedKey() string {
	return f.ring.secrets[credentials.Service+"/gateway-qa.hep.dev"]
}

// TestGatewayInstallRechecksKeyUnderLock: install reads the stored key again
// once it holds hep's lock and stops when another hep changed it meanwhile,
// so an uninstall --logout or another key cannot land between that read and
// the write.
func TestGatewayInstallRechecksKeyUnderLock(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	before := f.snapshot()
	changed := false
	// Another hep's key lands while this one waits for the lock.
	f.onRingGet = func(string) {
		if !changed && f.lockHeld() {
			changed = true
			f.ring.secrets[credentials.Service+"/gateway-qa.hep.dev"] = testKey2
		}
	}

	_, stderr, code := f.run("", "install", "--auth", "key", "--yes", "--harness", "omp,pi")
	if !changed || code != int(exit.Conflict) || !strings.Contains(stderr, "re-run") {
		t.Fatalf("install with a key changed meanwhile = %d (rechecked %v), %q", code, changed, stderr)
	}

	assertSame(t, before, f.snapshot(), "install with a key changed meanwhile")
}

// TestGatewayPastedKeyBeforeLock: the key prompt runs before hep takes its
// lock, so a person typing never blocks another hep.
func TestGatewayPastedKeyBeforeLock(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	// Leaves hep's lock file and no stored key.
	f.mustInstallThenLogout()

	prompted, locked := false, false
	f.terminal = true
	f.readSecret = func(string) ([]byte, error) {
		prompted, locked = true, f.lockHeld()

		return []byte(testKey + "\n"), nil
	}

	_, stderr, code := f.run("", "install", "--auth", "key", "--yes", "--harness", "omp")
	if code != 0 || !prompted || locked || f.storedKey() != testKey {
		t.Fatalf("install with a pasted key = %d (prompted %v, locked %v), %q", code, prompted, locked, stderr)
	}
}

func (f *fixture) mustInstallThenLogout() {
	f.t.Helper()

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp"); code != 0 {
		f.t.Fatalf("install = %d, %q", code, stderr)
	}

	if _, stderr, code := f.run("", "uninstall", "--yes", "--logout"); code != 0 || f.keyStored() {
		f.t.Fatalf("uninstall --logout = %d, %q", code, stderr)
	}
}

// TestGatewayOpenCodeKeyFileIsCompared: status and the repair read OpenCode's
// key file itself, not only the manifest: a file someone removed or changed
// is stale.
func TestGatewayOpenCodeKeyFileIsCompared(t *testing.T) {
	t.Parallel()

	for _, damage := range []string{"removed", "changed"} {
		f := newFixture(t)
		keyFile := ".config/hep/credentials/opencode-hep-qa-infra.key"

		if _, stderr, code := f.run(testKey, "install", "--auth",
			"key",
			"--yes",
			"--key-stdin",
			"--opencode-key-file",
			"--harness",
			"omp,opencode"); code != 0 {
			t.Fatalf("install = %d, %q", code, stderr)
		}

		if damage == "removed" {
			if err := os.Remove(f.path(keyFile)); err != nil {
				t.Fatal(err)
			}
		} else {
			f.write(keyFile, testKey2)
		}

		if stdout, _, _ := f.run("", "status"); !strings.Contains(
			stdout,
			"OpenCode's key file is missing or holds",
		) {
			t.Fatalf("%s: status misses the stale key file:\n%s", damage, stdout)
		}

		_, stderr, code := f.run("", "install", "--auth", "key", "--yes", "--harness", "omp")
		if code != int(exit.Usage) || !strings.Contains(stderr, "OpenCode's key file needs the new key") {
			t.Fatalf("%s: install without the opt-in = %d, %q", damage, code, stderr)
		}

		_, stderr, code = f.run("", "install", "--auth",
			"key",
			"--yes",
			"--force",
			"--opencode-key-file",
			"--harness",
			"omp")
		if code != 0 || f.read(keyFile) != testKey {
			t.Fatalf("%s: repair = %d, %q", damage, code, stderr)
		}

		if stdout, _, _ := f.run("", "status"); strings.Contains(stdout, "OpenCode's key file") {
			t.Fatalf("%s: status still reports a stale key file:\n%s", damage, stdout)
		}
	}
}

// lockHeld reports whether a hep command holds the gateway lock: whether
// the lock stays taken for lockProbe. A child process another parallel test
// forks shares this process's open files until it execs, so it can keep a
// lock hep already released taken for a moment; hep itself holds the lock
// for as long as the caller is inside it.
func (f *fixture) lockHeld() bool {
	f.t.Helper()

	file, err := os.Open(f.path(".config/hep/gateway/install.lock"))
	if err != nil {
		return false
	}

	defer func() {
		if err := file.Close(); err != nil {
			f.t.Error(err)
		}
	}()

	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()

	for deadline := time.Now().Add(lockProbe); ; <-tick.C {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return false
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.t.Fatal(err)
		}

		if time.Now().After(deadline) {
			return true
		}
	}
}

// lockProbe is how long lockHeld waits for the lock before calling it held.
const lockProbe = 500 * time.Millisecond

// TestGatewayOpenCodeKeySelfHeals: a key change stored in the keyring but
// not written to OpenCode's key file (the write failed) shows in status and
// reaches the file on the next run, without the key on stdin.
func TestGatewayOpenCodeKeySelfHeals(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	keyFile := ".config/hep/credentials/opencode-hep-qa-infra.key"
	credentialsDir := f.path(".config/hep/credentials")

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"omp,opencode"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	// The key file's directory refuses writes: the new key reaches the
	// keyring, then the key file write fails.
	//nolint:gosec // G302: read-only and still private, on purpose.
	if err := os.Chmod(credentialsDir, 0o500); err != nil {
		t.Fatal(err)
	}

	_, stderr, code := f.run(testKey2, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"omp")

	//nolint:gosec // G302: the private directory hep keeps, restored.
	if err := os.Chmod(credentialsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	if code == 0 || f.storedKey() != testKey2 || f.read(keyFile) != testKey {
		t.Fatalf("install with an unwritable key file = %d, %q", code, stderr)
	}

	stdout, _, _ := f.run("", "status")
	if !strings.Contains(stdout, "OpenCode's key file is missing or holds another key") ||
		!strings.Contains(stdout, "--opencode-key-file --force --env qa`") {
		t.Fatalf("status misses the stale key file:\n%s", stdout)
	}

	stdout, _, _ = f.run("", "status", "--json")
	if !strings.Contains(stdout, `"opencode_key_stale": true`) &&
		!strings.Contains(stdout, `"opencode_key_stale":true`) {
		t.Fatalf("status --json misses the stale key file:\n%s", stdout)
	}

	if _, stderr, code = f.run("", "install", "--auth", "key", "--yes",
		"--opencode-key-file",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("rerun = %d, %q", code, stderr)
	}

	if f.read(keyFile) != testKey2 {
		t.Fatal("the rerun left OpenCode's key file stale")
	}

	if stdout, _, _ = f.run("", "status"); strings.Contains(stdout, "OpenCode's key file") {
		t.Fatalf("status still reports a stale key file:\n%s", stdout)
	}
}

// TestGatewayPickerOpenCodeNeedsOptIn: the picker starts with OpenCode
// unticked, and refuses to tick it, without --opencode-key-file.
func TestGatewayPickerOpenCodeNeedsOptIn(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.terminal = true

	// OpenCode is the fourth harness; ticking it is refused, then q cancels.
	_, stderr, _ := f.run("4\nq\n", "install", "--auth", "key")
	if !strings.Contains(stderr, "4. [ ] + OpenCode (cannot be set up)") {
		t.Fatalf("the picker ticks OpenCode without the opt-in:\n%s", stderr)
	}

	if strings.Contains(stderr, "[x] + OpenCode") || !strings.Contains(stderr, "--opencode-key-file") {
		t.Fatalf("the picker lets OpenCode be ticked without the opt-in:\n%s", stderr)
	}

	_, stderr, _ = f.run("q\n", "install", "--auth", "key", "--opencode-key-file")
	if !strings.Contains(stderr, "[x] + OpenCode") {
		t.Fatalf("the picker leaves OpenCode out with the opt-in:\n%s", stderr)
	}
}

func TestGatewayInstallRefusesBadKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	stdout, stderr, code := f.run(unknownKey, "install", "--auth", "key", "--yes", "--key-stdin",
		"--harness", "omp")
	if code != int(exit.Auth) || f.exists(".omp/agent/models.yml") || f.keyStored() ||
		strings.Contains(stdout+stderr, unknownKey) || !strings.Contains(stderr, "app.accounts.qa.hep.dev") {
		t.Fatalf("install with a refused key = %d: %s", code, stderr)
	}

	// A retired hep-v1- key and a foreign one are refused before any request.
	for _, key := range []string{"hep-v1-fixtureretiredkey0123456789", "sk-other", testKey + "x", testKey[:91] + "="} {
		stdout, stderr, code = f.run(key, "install", "--auth", "key", "--yes", "--key-stdin",
			"--harness", "omp")
		if code != int(exit.Usage) || f.keyStored() || strings.Contains(stdout+stderr, key) {
			t.Fatalf("install with a malformed key = %d: %s", code, stderr)
		}
	}
}

func TestGatewayTokenRefusesTerminal(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	ring, home := memRing{secrets: map[string]string{}}, t.TempDir()

	code := cli.Execute(context.Background(), &cli.Env{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &out, Keyring: ring,
		Source: config.Source{"HOME": home}, AccountHome: home,
		Terminal: func(any) bool { return true },
	}, []string{"gateway", "token", "--harness", "omp"})
	if code != int(exit.Blocked) || strings.Contains(out.String(), testKey) {
		t.Fatalf("token to a terminal = %d", code)
	}
}

// TestGatewayInstallRefusesReplaceableHep: install will not write a helper
// path another local user could later plant a program at (a shared temp
// directory, an other-writable directory, TMPDIR); it names the path and the
// fix, and changes nothing.
func TestGatewayInstallRefusesReplaceableHep(t *testing.T) {
	t.Parallel()

	cases := map[string]func(f *fixture) string{
		"shared temp directory": func(f *fixture) string {
			if err := os.Chmod(filepath.Dir(f.self), 0o777|os.ModeSticky); err != nil {
				f.t.Fatal(err)
			}

			return f.self
		},
		"other-writable directory": func(f *fixture) string {
			if err := os.Chmod(filepath.Dir(f.self), 0o707); err != nil { //nolint:gosec // G302: the unsafe case.
				f.t.Fatal(err)
			}

			return f.self
		},
		"TMPDIR": func(f *fixture) string {
			path := f.path("tmp/hep")
			writeExecutable(f.t, path)

			return path
		},
	}

	for name, place := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.write(".claude/settings.json", "{}\n")
			f.self = place(f)
			before := f.snapshot()

			_, stderr, code := f.run(testKey, "install", "--auth",
				"key",
				"--yes",
				"--key-stdin",
				"--harness",
				"claude-code")
			if code != int(exit.Blocked) || !strings.Contains(stderr, f.self) ||
				!strings.Contains(stderr, "~/.local/bin") {
				t.Fatalf("install from %s = %d, %q; want blocked naming the path and the fix", f.self, code, stderr)
			}

			assertSame(t, before, f.snapshot(), "a refused install")

			if len(f.ring.secrets) != 0 {
				t.Fatal("a refused install stored the key")
			}
		})
	}
}

// TestGatewayInstallOpenCodeRunsNoHelper: OpenCode reads a key file and
// never runs hep, so installing only it does not check (or warn about)
// where hep is.
func TestGatewayInstallOpenCodeRunsNoHelper(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	if err := os.Chmod(filepath.Dir(f.self), 0o777); err != nil { //nolint:gosec // G302: a directory anyone can write.
		t.Fatal(err)
	}

	_, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--opencode-key-file",
		"--harness",
		"opencode")
	if code != 0 || strings.Contains(stderr, f.self) {
		t.Fatalf("OpenCode-only install with hep in a shared directory = %d, %q; want it unchecked", code, stderr)
	}
}

// TestGatewayInstallWarnsGroupWritableHep: hep in a group-writable directory
// (a Homebrew /usr/local/bin is admin-writable) installs, with a warning on
// stderr naming the directory and the group.
func TestGatewayInstallWarnsGroupWritableHep(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".claude/settings.json", "{}\n")

	dir := filepath.Dir(f.self)
	if err := os.Chmod(dir, 0o770); err != nil { //nolint:gosec // G302: the warned case.
		t.Fatal(err)
	}

	group := strconv.Itoa(os.Getgid())
	if found, err := user.LookupGroupId(group); err == nil {
		group = found.Name
	}

	_, stderr, code := f.run(testKey, "install", "--auth",
		"key",
		"--yes",
		"--key-stdin",
		"--harness",
		"claude-code")
	if code != 0 || !strings.Contains(stderr, "hep: warning: "+dir+" is writable by group "+group+",") ||
		!strings.Contains(stderr, "~/.local/bin") {
		t.Fatalf("install from a group-writable directory = %d, %q; want it with a warning", code, stderr)
	}

	if body := f.read(".claude/settings.json"); !strings.Contains(body, `"apiKeyHelper": "`+f.self+" gateway token") {
		t.Fatalf("settings lack the helper:\n%s", body)
	}
}

// TestGatewayInstallNamesHomebrewLink: an install made before hep named
// Homebrew's link, whose helper the person then pointed at that link, is
// taken over without --force and is no longer reported as modified
// (hep-cli#177).
func TestGatewayInstallNamesHomebrewLink(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	prefix := privateDir(t)
	link := filepath.Join(prefix, "bin", "hep")
	f.self = filepath.Join(prefix, "Cellar", "hep", "0.1.11", "bin", "hep")
	writeExecutable(t, f.self)

	helper := func(path string) string { return `"apiKeyHelper": "` + path + " gateway token" }

	f.installClaudeKey()

	body := f.read(claudeSettings)
	if !strings.Contains(body, helper(f.self)) {
		t.Fatalf("settings lack the versioned helper:\n%s", body)
	}

	if err := os.Mkdir(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink("../Cellar/hep/0.1.11/bin/hep", link); err != nil {
		t.Fatal(err)
	}

	f.write(claudeSettings, strings.Replace(body, helper(f.self), helper(link), 1))

	if stdout, _, _ := f.run("", "status"); !strings.Contains(stdout, "modified: ") {
		t.Fatalf("status before the install = %q; want the edit", stdout)
	}

	f.installClaudeKey()

	if body = f.read(claudeSettings); !strings.Contains(body, helper(link)) {
		t.Fatalf("settings lack the link:\n%s", body)
	}

	if stdout, _, _ := f.run("", "status"); strings.Contains(stdout, "modified: ") {
		t.Fatalf("status after the install = %q; want no edit", stdout)
	}

	// Any other edit still needs --force.
	f.write(claudeSettings, strings.Replace(f.read(claudeSettings), helper(link), helper("/elsewhere/hep"), 1))

	_, stderr, code := f.run(testKey, "install", "--auth", "key", "--key-stdin", "--yes", "--harness",
		"claude-code")
	if code == 0 || !strings.Contains(stderr, "apiKeyHelper (edited)") {
		t.Fatalf("install over another edit = %d, %q; want it refused", code, stderr)
	}
}
