package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// hepmFiles are the files `hep install hepm` writes per harness, with what
// each must hold ({hep} is the fixture's hep executable).
var hepmFiles = map[string][]string{
	".omp/agent/mcp.json": {
		`"hepm-qa"`, `"type": "stdio"`, `"command": "{hep}"`,
		`"args": [`, `"serve"`, `"--server"`, `"hepm"`, `"cwd": "{home}"`,
	},
	".codex/config.toml": {
		"[mcp_servers.hepm-qa]", `command = "{hep}"`,
		`args = ["mcp", "serve", "--env", "qa", "--server", "hepm", "--auth", "key"]`, `model = "gpt-5"`,
	},
	".config/opencode/opencode.json": {
		`"mcp"`, `"hepm-qa"`, `"type": "local"`, `"enabled": true`, `"theme": "tokyonight"`,
	},
	".pi/agent/mcp.json": {`"hepm-qa"`, `"command": "{hep}"`, `"--server"`, `"cwd": "{home}"`},
}

// hepmExisting is what the person already has in those files.
var hepmExisting = map[string]string{
	".claude.json":                   "{\n  \"numStartups\": 7,\n  \"mcpServers\": {}\n}\n",
	".codex/config.toml":             "model = \"gpt-5\"\n",
	".config/opencode/opencode.json": "{\n  \"theme\": \"tokyonight\"\n}\n",
}

// TestHepmInstallPerHarness: hepm is one stdio server running `hep mcp
// serve` in every harness with an MCP client but Claude Code, which gets it
// from the hepos plugin; no file holds the key; a re-install changes
// nothing; uninstall restores every file.
func TestHepmInstallPerHarness(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	for rel, body := range hepmExisting {
		f.write(rel, body)
	}

	before := f.snapshot()

	stdout, stderr, code := f.run(testKey, "install", "hepm", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "omp,claude-code,codex,opencode,pi")
	if code != 0 || !strings.Contains(stderr, "from the hepos plugin") {
		t.Fatalf("install hepm = %d, %q, %q", code, stdout, stderr)
	}

	if f.read(".claude.json") != hepmExisting[".claude.json"] {
		t.Fatalf("hep install hepm wrote Claude Code's MCP servers:\n%s", f.read(".claude.json"))
	}

	// hepm keeps its own key, never the Gateway's credential.
	if f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"] != testKey ||
		f.ring.secrets[credentials.Service+"/gateway-qa.hepinfra.dev"] != "" {
		t.Fatalf("hepm's key is not stored as hepm-qa: %v", len(f.ring.secrets))
	}

	for rel, fragments := range hepmFiles {
		body := f.read(rel)
		for _, fragment := range fragments {
			fragment = strings.NewReplacer("{hep}", f.self, "{home}", f.home).Replace(fragment)
			if !strings.Contains(body, fragment) {
				t.Fatalf("%s lacks %q:\n%s", rel, fragment, body)
			}
		}
	}

	for rel, body := range f.snapshot() {
		if strings.Contains(body, testKey) {
			t.Fatalf("%s holds the key", rel)
		}
	}

	snapshot := f.snapshot()

	stdout, _, code = f.run("", "install", "hepm", "--auth", "key", "--yes", "--harness",
		"omp,claude-code,codex,opencode,pi")
	if code != 0 || strings.Count(stdout, "up to date") != 4 {
		t.Fatalf("re-install = %d, %q", code, stdout)
	}

	assertSame(t, snapshot, f.snapshot(), "re-install")

	if _, stderr, code = f.run("", "uninstall", "hepm", "--yes"); code != 0 {
		t.Fatalf("uninstall hepm = %d, %q", code, stderr)
	}

	after := f.snapshot()

	for _, rel := range []string{".config/hep/gateway/install.json"} {
		delete(before, rel)
		delete(after, rel)
	}

	// Without --logout the key stays.
	assertSame(t, before, without(after, ".config/hep/credentials"), "uninstall hepm")
}

// TestHepmUninstallLogout: --logout deletes hepm's own key (never the
// Gateway's), and is refused while other hepm installs for the environment
// still use it.
func TestHepmUninstallLogout(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.ring.secrets[credentials.Service+"/gateway-qa.hepinfra.dev"] = testKey2

	if _, stderr, code := f.run(testKey, "install", "hepm", "--auth", "key", "--key-stdin", "--yes",
		"--harness", "omp,codex"); code != 0 {
		t.Fatalf("install hepm = %d, %q", code, stderr)
	}

	before := f.snapshot()

	_, stderr, code := f.run("", "uninstall", "hepm", "--yes", "--harness", "omp", "--logout")
	if code != int(exit.Usage) || !strings.Contains(stderr, "codex") {
		t.Fatalf("uninstall --logout while codex uses the key = %d, %q", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "refused --logout")

	if f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"] != testKey {
		t.Fatal("the refused --logout deleted the key")
	}

	stdout, stderr, code := f.run("", "uninstall", "hepm", "--yes", "--harness", "omp,codex", "--logout")
	if code != 0 || !strings.Contains(stdout, "Deleted the stored hepos MCP Gateway key") {
		t.Fatalf("uninstall --logout = %d, %q, %q", code, stdout, stderr)
	}

	if _, ok := f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"]; ok {
		t.Fatal("--logout left hepm's key")
	}

	if f.ring.secrets[credentials.Service+"/gateway-qa.hepinfra.dev"] != testKey2 {
		t.Fatal("hepm's --logout deleted the Gateway's key")
	}
}

func without(files map[string]string, prefix string) map[string]string {
	out := map[string]string{}

	for rel, body := range files {
		if !strings.HasPrefix(rel, prefix) {
			out[rel] = body
		}
	}

	return out
}

// TestHepmAndGatewayShareCodexConfig: the Gateway and hepm manage their own
// values in Codex's config.toml; removing one keeps the other's.
func TestHepmAndGatewayShareCodexConfig(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.write(".codex/config.toml", "model = \"gpt-5\"\n")
	before := f.snapshot()

	for _, args := range [][]string{
		{"install", "gateway", "--auth", "key", "--key-stdin", "--yes", "--harness", "codex"},
		{"install", "hepm", "--auth", "key", "--key-stdin", "--yes", "--harness", "codex"},
		{"uninstall", "gateway", "--yes"},
	} {
		stdin := ""
		if args[0] == "install" {
			stdin = testKey
		}

		if _, stderr, code := f.run(stdin, args...); code != 0 {
			t.Fatalf("%v = %d, %q", args, code, stderr)
		}
	}

	body := f.read(".codex/config.toml")
	if !strings.Contains(body, "[mcp_servers.hepm-qa]") || strings.Contains(body, "model_providers") {
		t.Fatalf("after removing the Gateway:\n%s", body)
	}

	if _, stderr, code := f.run("", "uninstall", "hepm", "--yes"); code != 0 {
		t.Fatalf("uninstall hepm = %d, %q", code, stderr)
	}

	if got := f.read(".codex/config.toml"); got != before[".codex/config.toml"] {
		t.Fatalf("config.toml after both uninstalls:\n%s", got)
	}

	stdout, _, code := f.run("", "status", "--json")
	if code != 0 || !strings.Contains(stdout, `"hepm"`) || !strings.Contains(stdout, `"gateway"`) {
		t.Fatalf("status --json = %d, %s", code, stdout)
	}
}

// TestMCPServeBridgesWithTheStoredKey: the stdio server forwards the
// harness's messages to hepm with the stored key and writes the answers;
// the key reaches neither its output nor its log.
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

	if _, stderr, code := f.run(testKey, "install", "hepm", "--auth", "key", "--key-stdin", "--yes", "--harness",
		"omp"); code != 0 {
		t.Fatalf("install = %d, %q", code, stderr)
	}

	stdout, stderr, code := f.run(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`+"\n",
		"mcp", "serve", "--server", "hepm", "--auth", "key")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"hepm"`) || authorized.Load() != 1 {
		t.Fatalf("serve = %d, %q, %q (authorized %d)", code, stdout, stderr, authorized.Load())
	}

	if strings.Contains(stdout+stderr, testKey) {
		t.Fatal("serve printed the key")
	}
}

// TestMCPServeNeedsAKey: without a stored key the server stops at once,
// naming the install command.
func TestMCPServeNeedsAKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	_, stderr, code := f.run("", "mcp", "serve", "--server", "hepm")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hep install hepm") {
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
	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")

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

	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")
	stdout = f.mustRun("", "uninstall", "hepm", "--yes", "--logout")

	if config := f.read(".omp/agent/mcp.json"); strings.Contains(config, "hepm-qa") ||
		!strings.Contains(config, "suite-qa") {
		t.Fatalf("uninstall hepm beside the retired Suite left:\n%s", config)
	}

	if f.session() != "" {
		t.Fatalf("the retired Suite record kept hep's sign-in: %q", stdout)
	}
}
