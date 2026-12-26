package cli_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// hadHepm puts hep's own stdio hepm server into the targets, as an earlier hep
// installed it.
func (f *fixture) hadHepm(auth string, targets ...string) {
	f.t.Helper()

	service, err := gateway.NewService(f.source(), f.ring, f.self, f.path("project"))
	if err != nil {
		f.t.Fatal(err)
	}

	service.Run = f.runHarness

	profile, err := gateway.LookupProfile("qa")
	if err != nil {
		f.t.Fatal(err)
	}

	var harnesses []gateway.Detected

	for _, d := range service.Detect(f.t.Context()) {
		for _, target := range targets {
			if id, profile := gateway.ParseTarget(target); id == d.ID {
				if id == "omp" && profile == "" {
					profile = gateway.DefaultOMPProfile
				}

				harnesses = append(harnesses, d.WithProfile(profile))
			}
		}
	}

	unlock, err := service.Lock()
	if err != nil {
		f.t.Fatal(err)
	}
	defer unlock()

	args := []string{"mcp", "serve", "--env", "qa", "--server", "hepm", "--auth", auth}

	plan, err := service.PlanInstall(f.t.Context(), gateway.InstallRequest{
		Product: "hepm", Profile: profile, Auth: auth, Harnesses: harnesses,
		Items: func(_ gateway.PlanInput, d gateway.Detected) ([]gateway.Item, error) {
			server := map[string]any{"command": f.self, "args": args}
			item := gateway.Item{Kind: gateway.KindJSON, Path: []string{"mcpServers", "hepm-qa"}, Mode: 0o600}

			switch d.ID {
			case "omp":
				dir, err := gateway.OMPAgentDir(f.source(), f.home, d.Profile)
				if err != nil {
					return nil, err
				}

				item.File = filepath.Join(dir, "mcp.json")
			case "claude-code":
				item.File = f.path(".claude.json")
			case "codex":
				item.File, item.Kind = f.path(".codex/config.toml"), gateway.KindTOMLTable
				item.Path[0] = "mcp_servers"
			case "opencode":
				item.File, item.Path[0] = f.path(".config/opencode/opencode.json"), "mcp"
			case "pi":
				item.File = f.path(".pi/agent/mcp.json")
			}

			var err error

			item.Value, err = sonic.ConfigStd.Marshal(server)

			return []gateway.Item{item}, err
		},
	})
	if err == nil {
		err = service.Apply(plan)
	}

	if err != nil {
		f.t.Fatal(err)
	}
}

// hepmExisting is what the person already has in the files hep's own hepm
// server was written to.
var hepmExisting = map[string]string{
	".claude.json":                   "{\n  \"numStartups\": 7,\n  \"mcpServers\": {}\n}\n",
	".codex/config.toml":             "model = \"gpt-5\"\n",
	".config/opencode/opencode.json": "{\n  \"theme\": \"tokyonight\"\n}\n",
}

// TestInstallReplacesHepmServers: once a tool has the hepos plugin, hep takes
// out the stdio hepm server an earlier hep added to it, and nothing of the
// person's; a tool whose plugin did not install keeps its server.
func TestInstallReplacesHepmServers(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for rel, body := range hepmExisting {
		f.write(rel, body)
	}

	f.hadHepm("login", "omp", "claude-code", "codex", "opencode", "pi")

	files := []string{
		".omp/agent/mcp.json", ".claude.json", ".codex/config.toml", ".config/opencode/opencode.json",
		".pi/agent/mcp.json",
	}
	for _, rel := range files {
		if !strings.Contains(f.read(rel), "hepm-qa") {
			t.Fatalf("%s has no hepm server to begin with", rel)
		}
	}

	f.onHarness = func(name string, args []string) error {
		if name == "opencode" && args[0] == "plugin" {
			return errors.New("offline")
		}

		return nil
	}

	stdout, stderr, code := f.run("", "install", "--yes", "--harness", "omp,claude-code,codex,opencode,pi")
	if code != int(exit.Failure) || !strings.Contains(stderr, "OpenCode") || !strings.Contains(stderr, "offline") {
		t.Fatalf("install = %d, %q, %q", code, stdout, stderr)
	}

	for _, rel := range files {
		has := f.exists(rel) && strings.Contains(f.read(rel), "hepm-qa")
		if want := strings.Contains(rel, "opencode"); has != want {
			t.Errorf("%s has hep's server: %v, want %v", rel, has, want)
		}
	}

	if got := f.read(".claude.json"); got != hepmExisting[".claude.json"] {
		t.Errorf(".claude.json = %q", got)
	}

	if !strings.Contains(f.read(".codex/config.toml"), `model = "gpt-5"`) {
		t.Error("Codex lost the person's settings")
	}
}

// TestInstallKeepsAChangedHepmServer: a server the person changed is theirs
// until --force.
func TestInstallKeepsAChangedHepmServer(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.hadHepm("login", "omp")
	f.write(".omp/agent/mcp.json", strings.Replace(f.read(".omp/agent/mcp.json"), f.self, "/my/hep", 1))

	_, stderr, code := f.run("", "install", "--yes", "--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "you changed hep's hepos MCP Gateway server in omp") ||
		!strings.Contains(f.read(".omp/agent/mcp.json"), "/my/hep") {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	f.mustRun("", "install", "--yes", "--harness", "omp", "--force")

	if f.exists(".omp/agent/mcp.json") {
		t.Fatalf("--force left %s", f.read(".omp/agent/mcp.json"))
	}
}

// TestHepmUninstallLogout: --logout deletes hepm's own key too, and is refused
// while other tools still use it.
func TestHepmUninstallLogout(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.ring.secrets[credentials.Service+"/hepm-qa.hep.dev"] = testKey
	f.hadHepm("key", "omp", "codex")

	before := f.snapshot()

	_, stderr, code := f.run("", "uninstall", "--yes", "--harness", "omp", "--logout")
	if code != int(exit.Usage) || !strings.Contains(stderr, "Codex still uses; uninstall it too") {
		t.Fatalf("uninstall --logout while codex uses the key = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "refused --logout")

	if f.ring.secrets[credentials.Service+"/hepm-qa.hep.dev"] != testKey {
		t.Fatal("the refused --logout deleted the key")
	}

	stdout, stderr, code := f.run("", "uninstall", "--yes", "--harness", "omp,codex", "--logout")
	if code != 0 || !strings.Contains(stdout, "Deleted the stored key") {
		t.Fatalf("uninstall --logout = %d, %q, %q", code, stdout, stderr)
	}

	if _, ok := f.ring.secrets[credentials.Service+"/hepm-qa.hep.dev"]; ok || f.exists(".omp/agent/mcp.json") {
		t.Fatal("--logout left hepm's key or server")
	}
}

// serveOnce starts and ends hep's stdio server, which leaves its access token
// cached.
func (f *fixture) serveOnce() {
	f.t.Helper()
	f.mustRun("", "mcp", "serve", "--server", "hepm", "--auth", "login")
}

// TestMCPServeBridgesWithTheStoredKey: the stdio server forwards the
// harness's messages to hepm with the key `hep key store hepm` stored and writes
// the answers, until `hep key remove hepm`; no output or log holds the key.
func TestMCPServeBridgesWithTheStoredKey(t *testing.T) {
	t.Parallel()

	var authorized atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)

			return
		}

		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		authorized.Add(1)

		body, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(body), `"initialize"`) {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",`+
			`"capabilities":{},"serverInfo":{"name":"hepm","version":"1"}}}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	f := newFixture(t)
	f.hepm = server.URL

	if _, stderr, code := f.run("", "key", "store", "hepm", testKey); code != int(exit.Usage) ||
		strings.Contains(stderr, testKey) {
		t.Fatalf("a key as an argument = %d, %q", code, stderr)
	}

	stored := f.mustRun(testKey+"\n", "key", "store", "hepm", "--key-stdin")
	if strings.Contains(stored, testKey) ||
		!strings.Contains(stored, "`hep mcp serve --env qa --server hepm --auth key`") {
		t.Fatalf("key store hepm = %q", stored)
	}

	serve := []string{"mcp", "serve", "--server", "hepm", "--auth", "key"}

	stdout, stderr, code := f.run(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n", serve...)
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"hepm"`) || authorized.Load() != 1 {
		t.Fatalf("serve = %d, %q, %q (authorized %d)", code, stdout, stderr, authorized.Load())
	}

	if strings.Contains(stdout+stderr, testKey) {
		t.Fatal("serve printed the key")
	}

	f.mustRun("", "key", "remove", "hepm")

	if _, stderr, code = f.run("", serve...); code != int(exit.Auth) ||
		!strings.Contains(stderr, "`hep key store hepm --env qa`") {
		t.Fatalf("serve after key remove = %d, %q", code, stderr)
	}
}

// TestMCPServeNeedsAKey: without a stored key the server stops at once,
// naming what replaces it.
func TestMCPServeNeedsAKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run("", "mcp", "serve", "--server", "hepm")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hep install --env qa") {
		t.Fatalf("serve without a key = %d, %q", code, stderr)
	}
}

// TestRetiredSuiteRecord: a manifest from a hep that still installed the
// Suite MCP keeps its record; hep no longer has the product, so status and
// uninstall skip it (its harness entry stays for manual cleanup) while hepm
// installs and uninstalls beside it and --logout still signs hep out.
func TestRetiredSuiteRecord(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.hadHepm("login", "omp")

	const manifest = ".config/hep/gateway/install.json"
	f.write(manifest, strings.ReplaceAll(f.read(manifest), "hepm", "suite"))
	f.write(".omp/agent/mcp.json", strings.ReplaceAll(f.read(".omp/agent/mcp.json"), "hepm", "suite"))

	stdout := f.mustRun("", "status", "--json")
	if strings.Contains(stdout, "suite") {
		t.Fatalf("status reports the retired Suite: %s", stdout)
	}

	if _, stderr, code := f.run("", "uninstall", "suite", "--yes"); code != int(exit.Usage) {
		t.Fatalf("uninstall suite = %d, %q", code, stderr)
	}

	f.hadHepm("login", "omp")
	stdout = f.mustRun("", "uninstall", "--yes", "--logout")

	if config := f.read(".omp/agent/mcp.json"); strings.Contains(config, "hepm-qa") ||
		!strings.Contains(config, "suite-qa") {
		t.Fatalf("uninstall beside the retired Suite left:\n%s", config)
	}

	if f.session() != "" {
		t.Fatalf("the retired Suite record kept hep's sign-in: %q", stdout)
	}
}
