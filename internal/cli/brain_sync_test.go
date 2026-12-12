package cli_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainSyncConfig = "version: 1\ninclude:\n  - scope: /company\n    subject: go/**\n    kinds: [learning]\n" +
		"    applies_to: {paths: ['**/*.go'], languages: [go]}\nbudget_lines: 100\n"
	brainRuleDir   = ".claude/rules/brain"
	brainRenderKey = "check-only-fixture-credential"
	brainRule      = "---\npaths: [**/*.go]\n---\nGo rule\n"
)

func brainCheckout(t *testing.T, env *cli.Env) string {
	t.Helper()

	root := t.TempDir()

	subdir := filepath.Join(root, "nested")
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatal(err)
	}

	brainFile(t, root, ".git/config", "[remote \"origin\"]\n\turl = git@github.com:Acme/Widgets.git\n")
	brainFile(t, root, ".git/HEAD", "ref: refs/heads/main\n")

	for _, dir := range []string{".git/objects", ".git/refs"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	brainFile(t, root, ".brain.yaml", brainSyncConfig)

	env.Getwd = func() (string, error) { return subdir, nil }

	return root
}

func brainFile(t *testing.T, root, name, content string) {
	t.Helper()

	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func brainRead(t *testing.T, root, name string) string {
	t.Helper()

	body, err := fs.ReadFile(os.DirFS(root), name)
	if err != nil {
		t.Fatal(err)
	}

	return string(body)
}

func brainMissing(t *testing.T, root, name string) {
	t.Helper()

	if _, err := os.Lstat(filepath.Join(root, name)); !os.IsNotExist(err) {
		t.Fatalf("expected no %s: %v", name, err)
	}
}

func TestBrainSyncCommittedAndPersonal(t *testing.T) {
	var committed, personal atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Repository string `json:"repository"`
			Mode       string `json:"mode"`
			Budget     int    `json:"budget_lines"`
			Selection  struct {
				Include []struct {
					Scope   string   `json:"scope"`
					Subject string   `json:"subject"`
					Kinds   []string `json:"kinds"`
					Applies struct {
						Paths     []string `json:"paths"`
						Languages []string `json:"languages"`
					} `json:"applies_to"`
				} `json:"include"`
			} `json:"selection"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/render" ||
			sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil ||
			req.Repository != "Acme/Widgets" ||
			req.Budget != 100 {
			t.Error("invalid render request")
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		scopes := make([]string, 0, len(req.Selection.Include))
		for _, selector := range req.Selection.Include {
			scopes = append(scopes, selector.Scope)
		}

		w.Header().Set("Content-Type", "application/json")

		switch req.Mode {
		case "committed":
			committed.Add(1)

			if strings.Join(scopes, ",") != "/company" || req.Selection.Include[0].Subject != "go/**" ||
				strings.Join(req.Selection.Include[0].Kinds, ",") != "learning" ||
				strings.Join(req.Selection.Include[0].Applies.Paths, ",") != "**/*.go" ||
				strings.Join(req.Selection.Include[0].Applies.Languages, ",") != "go" {
				t.Error("committed request received the wrong selectors")
			}

			fmt.Fprintf(
				w,
				`{"resolution_etag":"committed-etag","agents_md":"Shared memory\n","rules":[{"name":"go.md","content":%q}],"ignored_excludes":[{"reason":"mandatory","detail":"private ignore reason"}]}`,
				brainRule,
			)
		case "personal":
			personal.Add(1)

			if strings.Join(scopes, ",") != "/company,/me,/teams/guild" {
				t.Error("personal selectors not merged in order")
			}

			fmt.Fprint(
				w,
				`{"resolution_etag":"personal-etag","agents_md":"not for AGENTS","rules":[{"name":"private.md","content":"not for rules"}],"personal_md":"Private memory\n"}`,
			)
		default:
			t.Error("invalid render mode")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	root := brainCheckout(t, &env)
	env.Source["HEP_BRAIN_RENDER_TOKEN"] = brainRenderKey
	env.Source["GITHUB_REPOSITORY_ID"] = "99999"

	brainFile(t, root, ".gitignore", "/.brain.local.yaml\n/CLAUDE.local.md\n")
	brainFile(t, env.Source["HOME"], ".config/hep/brain.yaml", "include: [{scope: /me}]\n")
	brainFile(t, root, ".brain.local.yaml", "include: [{scope: /teams/guild}]\n")
	brainFile(
		t,
		root,
		"AGENTS.md",
		"Unmanaged intro\r\n\r\n<!-- hep-brain:begin etag=old -->\nold\n<!-- hep-brain:end -->\nUnmanaged footer",
	)
	brainFile(t, root, brainRuleDir+"/old.md", "obsolete")
	brainFile(t, root, brainRuleDir+"/handwritten.txt", "retain")

	_, warning := brainExecute(t, env, "", exit.OK, "sync", "--dry-run")
	if !strings.Contains(warning, "ignored excludes for mandatory learnings or accepted decisions") ||
		strings.Contains(warning, "private ignore reason") {
		t.Fatalf("expected a sanitized warning for ignored excludes: %s", warning)
	}

	if !strings.Contains(brainRead(t, root, "AGENTS.md"), "old\n") ||
		brainRead(t, root, brainRuleDir+"/old.md") != "obsolete" {
		t.Fatal("dry-run changed output")
	}

	brainMissing(t, root, "CLAUDE.local.md")
	brainExecute(t, env, "", exit.OK, "sync")

	want := "Unmanaged intro\r\n\r\n<!-- hep-brain:begin etag=committed-etag -->\nShared memory\n<!-- hep-brain:end -->\nUnmanaged footer"
	if got := brainRead(t, root, "AGENTS.md"); got != want {
		t.Fatalf("managed replacement changed unmanaged content: %q", got)
	}

	if got := brainRead(t, root, brainRuleDir+"/go.md"); got != brainRule {
		t.Fatalf("rule = %q", got)
	}

	if got := brainRead(t, root, "CLAUDE.local.md"); !strings.Contains(got, "Private memory") {
		t.Fatal("missing personal output")
	}

	brainMissing(t, root, brainRuleDir+"/old.md")
	brainMissing(t, root, brainRuleDir+"/private.md")

	if brainRead(t, root, brainRuleDir+"/handwritten.txt") != "retain" {
		t.Fatal("sync changed a non-Markdown file in the managed rules directory")
	}

	if committed.Load() != 2 || personal.Load() != 2 {
		t.Fatal("expected one request of each mode per render")
	}
}

func TestBrainSyncCheckDriftAndIsolation(t *testing.T) {
	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		var req map[string]json.RawMessage
		if r.Method != http.MethodPost || r.URL.Path != "/v1/render" ||
			r.Header.Get("Authorization") != "Bearer "+brainRenderKey ||
			sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil || string(req["repository"]) != `"4231"` ||
			string(req["mode"]) != `"committed"` || string(req["check"]) != "true" ||
			strings.Contains(string(req["selection"]), "/me") {
			t.Error("check did not use isolated render credentials and committed input")
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		var status int

		switch requests.Load() {
		case 7:
			status = http.StatusUnauthorized
		case 8:
			status = http.StatusUnprocessableEntity
		case 9:
			status = http.StatusServiceUnavailable
		}

		if status != 0 {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"detail":%q}`, brainRenderKey+" private body")

			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(
			w,
			`{"resolution_etag":"current","agents_md":"private body\n","rules":[{"name":"go.md","content":"rule\n"}]}`,
		)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	env := cli.Env{Source: config.Source{
		"HOME": home, "HEP_BRAIN_API_URL": server.URL, "HEP_BRAIN_API_KEY": "invalid workspace key",
		"HEP_BRAIN_RENDER_TOKEN": brainRenderKey, "GITHUB_REPOSITORY_ID": "4231",
	}}
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.local.yaml", "bad: [ malformed personal")
	brainFile(t, home, ".config/hep/brain.yaml", "local config should never be read [")
	brainFile(t, root, "CLAUDE.local.md", "user local text")

	run := func(want exit.Code) string {
		t.Helper()

		out, stderr := brainExecute(t, env, "", want, "sync", "--check")
		if strings.Contains(out+stderr, "private body") || strings.Contains(out+stderr, brainRenderKey) {
			t.Fatal("check leaked rendered content or bearer")
		}

		return stderr
	}

	run(exit.Conflict)
	brainMissing(t, root, "AGENTS.md")

	block := "<!-- hep-brain:begin etag=current -->\nprivate body\n<!-- hep-brain:end -->\n"
	brainFile(t, root, "AGENTS.md", "Fresh unmanaged text\n"+block)
	run(exit.Conflict)
	brainMissing(t, root, brainRuleDir+"/go.md")
	brainFile(t, root, brainRuleDir+"/go.md", "old rule\n")
	run(exit.Conflict)
	brainFile(t, root, brainRuleDir+"/go.md", "rule\n")
	brainFile(t, root, brainRuleDir+"/obsolete.md", "old rule\n")
	run(exit.Conflict)

	if err := os.Remove(filepath.Join(root, brainRuleDir, "obsolete.md")); err != nil {
		t.Fatal(err)
	}

	brainFile(t, root, "AGENTS.md", strings.Replace(block, "current", "stale", 1))
	run(exit.Conflict)
	brainFile(t, root, "AGENTS.md", block+"Unmanaged footer\n")
	run(exit.OK)

	if stderr := run(exit.Auth); !strings.Contains(stderr, "render credential") {
		t.Fatalf("missing render-specific auth error: %s", stderr)
	}

	if stderr := run(exit.Usage); !strings.Contains(stderr, "selection document") {
		t.Fatalf("missing invalid selection diagnostic: %s", stderr)
	}

	if stderr := run(exit.Failure); !strings.Contains(stderr, "service is available") {
		t.Fatalf("missing unavailable service diagnostic: %s", stderr)
	}

	if requests.Load() != 9 || brainRead(t, root, "CLAUDE.local.md") != "user local text" {
		t.Fatal("check retried auth using a different credential or modified personal output")
	}

	env.Source["HEP_BRAIN_RENDER_TOKEN"] = ""
	brainExecute(t, env, "", exit.Auth, "sync", "--check")

	if requests.Load() != 9 {
		t.Fatal("an empty render credential fell back to a workspace credential")
	}
}

func TestBrainInitUsesChain(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/resolve" || r.URL.Query().Get("repository") != "42" {
			t.Error("invalid resolve request")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(
			w,
			`{"chain":["/company","/teams/payments","/repos/acme/widgets"],"items":[],"trace":[],"resolution_etag":"abc"}`,
		)
	})

	root := brainCheckout(t, &env)
	if err := os.Remove(filepath.Join(root, ".brain.yaml")); err != nil {
		t.Fatal(err)
	}

	brainFile(t, root, ".gitignore", "# Preserve this\nsecrets\n")
	brainExecute(t, env, "", exit.OK, "init", "--repo", "42")

	starter := brainRead(t, root, ".brain.yaml")
	for _, want := range []string{"version: 1", "scope: /company", "scope: /teams/payments", "scope: /repos/acme/widgets"} {
		if !strings.Contains(starter, want) {
			t.Fatalf("starter config missing %q: %s", want, starter)
		}
	}

	if got := brainRead(t, root, ".gitignore"); !strings.HasPrefix(got, "# Preserve this\nsecrets\n") ||
		!strings.Contains(got, "/.brain.local.yaml\n") || !strings.Contains(got, "/CLAUDE.local.md\n") {
		t.Fatalf("gitignore did not retain existing entries and ignore local output: %q", got)
	}

	brainMissing(t, root, "AGENTS.md")
	brainMissing(t, root, "CLAUDE.local.md")
	brainExecute(t, env, "", exit.Conflict, "init", "--repo", "42")
}

func TestBrainSyncRejectsBadPathsAndDocuments(t *testing.T) {
	var requests atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(
			w,
			`{"resolution_etag":"ok","agents_md":"Shared text","rules":[{"name":"../outside.md","content":"wrong"}]}`,
		)
	})
	root := brainCheckout(t, &env)
	outside := t.TempDir()
	brainFile(t, outside, "AGENTS.md", "outside")

	for _, cfg := range []string{
		"version: 1\noutputs: {agents_md: '../AGENTS.md'}\n",
		"version: 1\noutputs: {path_rules: .git/hooks}\n",
		"version: 1\ninclude: [{scpoe: /company}]\n",
		"version: 1\ninclude: [{scope: /me}]\n",
		"version: 1\ninclude: [{scope: true}]\n",
		"version: 1\n---\nversion: 1\n",
	} {
		brainFile(t, root, ".brain.yaml", cfg)
		brainExecute(t, env, "", exit.Usage, "sync", "--check", "--repo", "42")
	}

	brainFile(t, root, ".brain.yaml", brainSyncConfig)

	if err := os.Symlink(filepath.Join(outside, "AGENTS.md"), filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.Usage, "sync", "--check", "--repo", "42")

	if requests.Load() != 0 || brainRead(t, outside, "AGENTS.md") != "outside" {
		t.Fatal("invalid paths reached the service or changed files outside the checkout")
	}

	if err := os.Remove(filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.Failure, "sync", "--repo", "42")
	brainMissing(t, root, "AGENTS.md")
	brainMissing(t, outside, "outside.md")
}

func TestBrainSyncPersonalOutputMustBeIgnored(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode string `json:"mode"`
		}

		if sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("unreadable render request")
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Mode == "personal" {
			fmt.Fprint(w, `{"resolution_etag":"local","agents_md":"","rules":[],"personal_md":"only for me"}`)

			return
		}

		fmt.Fprint(w, `{"resolution_etag":"committed","agents_md":"shared","rules":[]}`)
	})
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.local.yaml", "outputs: {local: .claude/PRIVATE.md}\n")

	brainExecute(t, env, "", exit.Usage, "sync")
	brainMissing(t, root, "AGENTS.md")
	brainMissing(t, root, ".claude/PRIVATE.md")
	brainFile(t, root, ".gitignore", "/.claude/PRIVATE.md\n")
	brainExecute(t, env, "", exit.OK, "sync")

	if got := brainRead(t, root, ".claude/PRIVATE.md"); !strings.Contains(got, "only for me") {
		t.Fatal("expected the ignored custom file to receive the personal output")
	}

	brainMissing(t, root, "CLAUDE.local.md")
}
