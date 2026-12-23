package cli_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainSyncProject = "version: 1\nproject: widgets\n"
	brainSyncConfig  = brainSyncProject + "include:\n  - scope: /company\n    subject: go/**\n    kinds: [learning]\n" +
		"    applies_to: {paths: ['**/*.go'], languages: [go]}\nbudget_tokens: 100\n"
	brainRuleDir   = ".claude/rules/brain"
	brainRenderKey = "check-only-fixture-credential"
	brainRule      = "---\npaths: [**/*.go]\n---\nGo rule\n"
)

func brainCheckout(t *testing.T, env *cli.Env) string {
	t.Helper()

	root := brainInitCheckout(t, env, "services")
	brainFile(t, root, ".brain.yaml", brainSyncConfig)

	return root
}

func brainInitCheckout(t *testing.T, env *cli.Env, name string) string {
	t.Helper()

	root := filepath.Join(t.TempDir(), name)

	subdir := filepath.Join(root, "nested")
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatal(err)
	}

	brainFile(t, root, ".git/config", "")
	brainFile(t, root, ".git/HEAD", "ref: refs/heads/main\n")

	for _, dir := range []string{".git/objects", ".git/refs"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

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
			Project   string          `json:"project"`
			Mode      string          `json:"mode"`
			Budget    int             `json:"budget_tokens"`
			Committed json.RawMessage `json:"committed_selection"`
			Selection struct {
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
			req.Project != "widgets" ||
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

			if req.Committed != nil || strings.Join(scopes, ",") != "/company" ||
				req.Selection.Include[0].Subject != "go/**" ||
				strings.Join(req.Selection.Include[0].Kinds, ",") != "learning" ||
				strings.Join(req.Selection.Include[0].Applies.Paths, ",") != "**/*.go" ||
				strings.Join(req.Selection.Include[0].Applies.Languages, ",") != "go" {
				t.Error("committed request received the wrong selectors")
			}

			fmt.Fprintf(
				w,
				`{"resolution_etag":"committed-etag","agents_md":"Shared memory\n","files":[],"rules":[{"name":"go.md","content":%q}],"ignored_excludes":[{"selector_index":0,"reason":"mandatory_learning","id":"private ignore reason"}]}`,
				brainRule,
			)
		case "personal":
			personal.Add(1)

			if !strings.Contains(string(req.Committed), `"scope":"/company"`) ||
				strings.Contains(
					string(req.Committed),
					"/me",
				) || strings.Contains(string(req.Committed), "/teams/guild") ||
				strings.Join(scopes, ",") != "/company,/me,/teams/guild" {
				t.Error("personal selectors not merged in order")
			}

			fmt.Fprint(
				w,
				`{"resolution_etag":"personal-etag","agents_md":"not for AGENTS","files":[],"rules":[{"name":"private.md","content":"not for rules"}],"personal_md":"Private memory\n","ignored_excludes":[{"selector_index":2,"reason":"accepted_decision"}]}`,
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
	brainFile(t, root, ".brain.yaml", brainSyncConfig+"exclude: [{tags: [shared]}]\n")
	brainFile(t, env.Source["HOME"], ".config/hep/brain.yaml", "include: [{scope: /me}]\nexclude: [{tags: [home]}]\n")
	brainFile(t, root, ".brain.local.yaml", "include: [{scope: /teams/guild}]\nexclude: [{tags: [local]}]\n")
	brainFile(
		t,
		root,
		"AGENTS.md",
		"Unmanaged intro\r\n\r\n<!-- hep-brain:begin etag=old -->\nold\n<!-- hep-brain:end -->\nUnmanaged footer",
	)

	obsolete := "obsolete\n<!-- hep-brain:rule " + brainRuleDir + "/old.md -->\n"
	brainFile(t, root, brainRuleDir+"/old.md", obsolete)
	brainFile(t, root, brainRuleDir+"/notes.md", "not a managed rule")
	brainFile(t, root, brainRuleDir+"/handwritten.txt", "retain")

	_, warning := brainExecute(t, env, "", exit.OK, "sync", "--dry-run")
	if !strings.Contains(warning, ".brain.yaml exclude[0]: mandatory learning") ||
		!strings.Contains(warning, ".brain.local.yaml exclude[0]: accepted decision") ||
		strings.Contains(warning, "private ignore reason") {
		t.Fatalf("expected a sanitized warning for ignored excludes: %s", warning)
	}

	if !strings.Contains(brainRead(t, root, "AGENTS.md"), "old\n") ||
		brainRead(t, root, brainRuleDir+"/old.md") != obsolete {
		t.Fatal("dry-run changed output")
	}

	brainMissing(t, root, "CLAUDE.local.md")
	brainExecute(t, env, "", exit.OK, "sync")

	want := "Unmanaged intro\r\n\r\n<!-- hep-brain:begin etag=committed-etag -->\n<!-- hep-brain:agents AGENTS.md -->\nShared memory\n<!-- hep-brain:end -->\nUnmanaged footer"
	if got := brainRead(t, root, "AGENTS.md"); got != want {
		t.Fatalf("managed replacement changed unmanaged content: %q", got)
	}

	if got := brainRead(
		t,
		root,
		brainRuleDir+"/go.md",
	); got != brainRule+"<!-- hep-brain:rule "+brainRuleDir+"/go.md -->\n" {
		t.Fatalf("rule = %q", got)
	}

	if got := brainRead(t, root, "CLAUDE.local.md"); !strings.Contains(got, "Private memory") {
		t.Fatal("missing personal output")
	}

	brainMissing(t, root, brainRuleDir+"/old.md")
	brainMissing(t, root, brainRuleDir+"/private.md")

	if brainRead(t, root, brainRuleDir+"/notes.md") != "not a managed rule" {
		t.Fatal("sync removed an unowned Markdown file")
	}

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
			sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil || string(req["project"]) != `"widgets"` ||
			req["repository"] != nil ||
			string(req["mode"]) != `"committed"` || string(req["check"]) != "true" ||
			req["committed_selection"] != nil || strings.Contains(string(req["selection"]), "/me") {
			t.Error("check did not use isolated render credentials and committed input")
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		var status int

		switch requests.Load() {
		case 8:
			status = http.StatusUnauthorized
		case 9:
			status = http.StatusUnprocessableEntity
		case 10:
			status = http.StatusServiceUnavailable
		case 11:
			status = http.StatusNotFound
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
			`{"resolution_etag":"current","agents_md":"private body\n","files":[{"path":"docs/private-manual.md","content":"private reference\n"}],"rules":[{"name":"go.md","content":"rule\n"}],"ignored_excludes":[{"selector_index":1,"reason":"accepted_decision","id":"private body"}]}`,
		)
	}))
	t.Cleanup(server.Close)

	home := t.TempDir()
	env := cli.Env{Source: config.Source{
		"HOME": home, "HEP_BRAIN_API_URL": server.URL, "HEP_BRAIN_API_KEY": "invalid workspace key",
		"HEP_BRAIN_RENDER_TOKEN": brainRenderKey, "GITHUB_REPOSITORY_ID": "4231",
	}}
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.yaml", brainSyncConfig+"exclude: [{tags: [other]}, {tags: [private-selector]}]\n")
	brainFile(t, root, ".brain.local.yaml", "bad: [ malformed personal")
	brainFile(t, home, ".config/hep/brain.yaml", "local config should never be read [")
	brainFile(t, root, "CLAUDE.local.md", "user local text")

	run := func(want exit.Code) string {
		t.Helper()

		out, stderr := brainExecute(t, env, "", want, "sync", "--check")
		if strings.Contains(out+stderr, "private") || strings.Contains(out+stderr, brainRenderKey) ||
			want == exit.Conflict && strings.Contains(stderr, "exclude[") {
			t.Fatal("check leaked rendered content or bearer")
		}

		return stderr
	}

	run(exit.Conflict)
	brainMissing(t, root, "AGENTS.md")

	block := "<!-- hep-brain:begin etag=current -->\n<!-- hep-brain:agents AGENTS.md -->\nprivate body\n<!-- hep-brain:end -->\n"
	brainFile(t, root, "AGENTS.md", "Fresh unmanaged text\n"+block)

	doc := "Notes\n<!-- hep-brain:begin etag=current -->\n<!-- hep-brain:file docs/private-manual.md -->\nprivate reference\n<!-- hep-brain:end -->\n"
	brainFile(t, root, "docs/private-manual.md", doc)
	run(exit.Conflict)
	brainMissing(t, root, brainRuleDir+"/go.md")
	brainFile(t, root, brainRuleDir+"/go.md", "old rule\n")
	run(exit.Conflict)
	brainFile(t, root, brainRuleDir+"/go.md", "rule\n<!-- hep-brain:rule "+brainRuleDir+"/go.md -->\n")
	brainFile(t, root, brainRuleDir+"/obsolete.md", "old rule\n<!-- hep-brain:rule "+brainRuleDir+"/obsolete.md -->\n")
	run(exit.Conflict)

	if err := os.Remove(filepath.Join(root, brainRuleDir, "obsolete.md")); err != nil {
		t.Fatal(err)
	}

	tampered := strings.Replace(doc, "private reference", "different contents", 1)
	brainFile(t, root, "docs/private-manual.md", tampered)
	run(exit.Conflict)

	if brainRead(t, root, "docs/private-manual.md") != tampered {
		t.Fatal("check repaired a stale document")
	}

	brainFile(t, root, "docs/private-manual.md", doc)
	brainFile(t, root, "AGENTS.md", strings.Replace(block, "current", "stale", 1))
	run(exit.Conflict)
	brainFile(t, root, "AGENTS.md", block+"Unmanaged footer\n")

	if warning := run(exit.OK); !strings.Contains(warning, ".brain.yaml exclude[1]: accepted decision") {
		t.Fatalf("check did not identify the ignored selector: %s", warning)
	}

	if stderr := run(exit.Auth); !strings.Contains(stderr, "render credential") {
		t.Fatalf("missing render-specific auth error: %s", stderr)
	}

	if stderr := run(exit.Usage); !strings.Contains(stderr, "selection document") {
		t.Fatalf("missing invalid selection diagnostic: %s", stderr)
	}

	if stderr := run(exit.Failure); !strings.Contains(stderr, "service is available") {
		t.Fatalf("missing unavailable service diagnostic: %s", stderr)
	}

	if stderr := run(exit.NotFound); !strings.Contains(stderr, "project slug") {
		t.Fatalf("missing project selection diagnostic: %s", stderr)
	}

	if requests.Load() != 11 || brainRead(t, root, "CLAUDE.local.md") != "user local text" {
		t.Fatal("check retried auth using a different credential or modified personal output")
	}

	env.Source["HEP_BRAIN_RENDER_TOKEN"] = ""
	brainExecute(t, env, "", exit.Auth, "sync", "--check")

	if requests.Load() != 11 {
		t.Fatal("an empty render credential fell back to a workspace credential")
	}
}

func TestBrainSyncMovedOutputs(t *testing.T) {
	for _, tc := range []struct {
		name, agents, rules string
		tracked             bool
	}{
		{"defaults", "AGENTS.md", brainRuleDir, false},
		{"tracked custom", "docs/agent.md", "docs/old-rules", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(
					w,
					`{"resolution_etag":"fresh","agents_md":"shared","files":[],"rules":[{"name":"go.md","content":"rule\n"}]}`,
				)
			})
			root := brainCheckout(t, &env)
			oldRule := tc.rules + "/go.md"

			brainFile(
				t,
				root,
				".brain.yaml",
				brainSyncProject+"outputs: {agents_md: "+tc.agents+", path_rules: "+tc.rules+"}\n",
			)
			brainExecute(t, env, "", exit.OK, "sync")
			block, rule := brainRead(t, root, tc.agents), brainRead(t, root, oldRule)
			human := "Intro\r\n" + block + "Footer"
			brainFile(t, root, tc.agents, human)
			brainFile(t, root, tc.rules+"/notes.md", "keep my notes")
			brainFile(t, root, "example.md", "```md\n"+block+rule+"```\n")
			brainFile(t, root, "private.md", strings.Replace(block, tc.agents, "private.md", 1))

			if tc.tracked {
				cmd := exec.CommandContext(
					t.Context(),
					"git",
					"update-index",
					"--add",
					"--",
					"docs/agent.md",
					"docs/old-rules/go.md",
					"example.md",
				)
				cmd.Dir = root
				cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}

				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("track fixtures: %v: %s", err, output)
				}
			}

			brainFile(t, root, ".brain.yaml", brainSyncProject+"outputs: {agents_md: new.md, path_rules: new-rules}\n")
			brainExecute(t, env, "", exit.OK, "sync")

			// A merge candidate can contain both fresh destinations and obsolete files.
			brainFile(t, root, oldRule, rule)
			brainExecute(t, env, "", exit.Conflict, "sync", "--check")
			brainExecute(t, env, "", exit.OK, "sync", "--dry-run")

			if brainRead(t, root, oldRule) != rule {
				t.Fatal("a read-only command removed a stale rule")
			}

			brainExecute(t, env, "", exit.OK, "sync")
			brainFile(t, root, tc.agents, human)
			brainExecute(t, env, "", exit.Conflict, "sync", "--check")

			if brainRead(t, root, tc.agents) != human {
				t.Fatal("check wrote a stale block")
			}

			brainExecute(t, env, "", exit.OK, "sync")

			if brainRead(t, root, tc.agents) != "Intro\r\nFooter" ||
				brainRead(t, root, tc.rules+"/notes.md") != "keep my notes" ||
				brainRead(t, root, "example.md") != "```md\n"+block+rule+"```\n" ||
				brainRead(t, root, "private.md") != strings.Replace(block, tc.agents, "private.md", 1) {
				t.Fatal("moving outputs damaged text outside the managed destinations")
			}

			brainMissing(t, root, oldRule)
			brainExecute(t, env, "", exit.OK, "sync", "--check")

			// Rules own the whole file even if an edit moves the marker away from EOF.
			edited := rule + "appended after generation\n"
			brainFile(t, root, oldRule, edited)
			brainExecute(t, env, "", exit.Conflict, "sync", "--check")

			if brainRead(t, root, oldRule) != edited {
				t.Fatal("check changed an edited obsolete rule")
			}

			brainExecute(t, env, "", exit.OK, "sync")
			brainMissing(t, root, oldRule)

			marker := "<!-- hep-brain:rule " + oldRule + " -->"
			notes := "Mention: " + marker + "\n" + marker + " (example)\n"
			brainFile(t, root, oldRule, notes)
			brainExecute(t, env, "", exit.OK, "sync", "--check")
			brainExecute(t, env, "", exit.OK, "sync")

			if brainRead(t, root, oldRule) != notes {
				t.Fatal("a partial ownership line claimed a handwritten file")
			}

			if err := os.Remove(filepath.Join(root, oldRule)); err != nil {
				t.Fatal(err)
			}

			brainFile(t, root, tc.agents, human)

			outside := t.TempDir()
			brainFile(t, outside, "rule.md", rule)

			if err := os.Symlink(filepath.Join(outside, "rule.md"), filepath.Join(root, oldRule)); err != nil {
				t.Fatal(err)
			}

			brainExecute(t, env, "", exit.Usage, "sync")

			if brainRead(t, outside, "rule.md") != rule || brainRead(t, root, tc.agents) != human {
				t.Fatal("unsafe retired path was not refused before applying changes")
			}
		})
	}
}

func TestBrainSyncMovedRulesWouldEraseHumanText(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"resolution_etag":"fresh","agents_md":"shared","files":[],"rules":[]}`)
	})
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.yaml", brainSyncProject+"outputs: {agents_md: docs/agent.md}\n")
	brainFile(t, root, "docs/agent.md", "Handwritten instructions\n")
	brainExecute(t, env, "", exit.OK, "sync")
	before := brainRead(t, root, "docs/agent.md")
	brainFile(t, root, ".brain.yaml", brainSyncProject+"outputs: {path_rules: docs}\n")
	brainExecute(t, env, "", exit.Conflict, "sync")

	if brainRead(t, root, "docs/agent.md") != before {
		t.Fatal("repurposing the parent directory erased handwritten instructions")
	}

	brainMissing(t, root, "AGENTS.md")
}

func TestBrainInitUsesChain(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/resolve?project=accounts" {
			t.Error("invalid resolve request")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(
			w,
			`{"chain":["/company","/teams/payments","/projects/accounts","/people/self"],"resolution_etag":"abc"}`,
		)
	})

	root := brainInitCheckout(t, &env, "services")
	brainFile(t, root, ".gitignore", "# Preserve this\nsecrets\n")
	brainExecute(t, env, "", exit.OK, "init", "--project", "accounts")

	starter := brainRead(t, root, ".brain.yaml")

	var cfg struct {
		Version int
		Project string
		Include []struct{ Scope string }
	}
	if err := yaml.Unmarshal([]byte(starter), &cfg); err != nil || cfg.Version != 1 ||
		cfg.Project != "accounts" || len(cfg.Include) != 2 ||
		cfg.Include[0].Scope != "/projects/accounts" || cfg.Include[1].Scope != "/company" {
		t.Fatalf("expected only the selected project and company: %s (%v)", starter, err)
	}

	if got := brainRead(t, root, ".gitignore"); !strings.HasPrefix(got, "# Preserve this\nsecrets\n") ||
		!strings.Contains(got, "/.brain.local.yaml\n") || !strings.Contains(got, "/CLAUDE.local.md\n") {
		t.Fatalf("gitignore did not retain existing entries and ignore local output: %q", got)
	}

	brainMissing(t, root, "AGENTS.md")
	brainMissing(t, root, "CLAUDE.local.md")
	brainExecute(t, env, "", exit.Conflict, "init", "--project", "accounts")
}

func TestBrainInitInfersProjectWithoutRemote(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/resolve?project=services" {
			t.Error("init did not resolve the checkout name")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"chain":["/projects/services","/company"],"resolution_etag":"abc"}`)
	})

	root := brainInitCheckout(t, &env, "services")
	brainExecute(t, env, "", exit.Usage, "init", "--repo", "org/services")
	brainExecute(t, env, "", exit.Usage, "init", "--project=")
	brainExecute(t, env, "", exit.Usage, "init", "--project", "/projects/services")
	brainExecute(t, env, "", exit.OK, "init")

	if got := brainRead(t, root, ".brain.yaml"); !strings.Contains(got, "project: services\n") {
		t.Fatalf("wrong project: %s", got)
	}
}

func TestBrainInitUsesOriginNameForNonSlugCheckout(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.RequestURI() == "/v1/scopes" {
			fmt.Fprint(w, `{"scopes":[{"id":"1","path":"/projects/billing"}]}`)

			return
		}

		if r.URL.RequestURI() != "/v1/resolve?project=billing" {
			t.Error("init did not resolve only the project name from origin")
		}

		fmt.Fprint(w, `{"chain":["/company","/projects/billing"],"resolution_etag":"abc"}`)
	})

	root := brainInitCheckout(t, &env, "dev.copy")

	if _, stderr := brainExecute(t, env, "", exit.Usage, "init"); !strings.Contains(stderr,
		"cannot tell which Brain project this repository is; you can read billing; run `hep brain init --project") {
		t.Errorf("no name to use: %s", stderr)
	}

	brainFile(t, root, ".git/config", "[remote \"origin\"]\n\turl = git@forge.example:finance/billing.git\n")
	brainExecute(t, env, "", exit.OK, "init")

	if got := brainRead(t, root, ".brain.yaml"); !strings.Contains(got, "project: billing\n") {
		t.Fatalf("wrong project: %s", got)
	}
}

func TestBrainInitRequiresBothResolvedScopesBeforeWriting(t *testing.T) {
	for _, chain := range []string{`["/company","/projects/other"]`, `["/projects/accounts"]`} {
		env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"chain":%s,"resolution_etag":"abc"}`, chain)
		})

		root := brainInitCheckout(t, &env, "services")
		brainExecute(t, env, "", exit.Failure, "init", "--project", "accounts")
		brainMissing(t, root, ".brain.yaml")
		brainMissing(t, root, ".gitignore")
	}
}

func TestBrainSyncRejectsBadPathsAndDocuments(t *testing.T) {
	var requests atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(
			w,
			`{"resolution_etag":"ok","agents_md":"Shared text","files":[],"rules":[{"name":"../outside.md","content":"wrong"}]}`,
		)
	})
	root := brainCheckout(t, &env)
	outside := t.TempDir()
	brainFile(t, outside, "AGENTS.md", "outside")

	brainExecute(t, env, "", exit.Usage, "sync", "--check", "--repo", "42")
	brainExecute(t, env, "", exit.Usage, "sync", "--project", "other")

	for _, cfg := range []string{
		"version: 1\n",
		"version: 1\nproject: /projects/widgets\n",
		"version: 1\nproject: Widgets\n",
		"version: 1\nproject: true\n",
		brainSyncProject + "repository: acme/widgets\n",
		brainSyncProject + "include: [{scope: /repos/acme/widgets}]\n",
		brainSyncProject + "include: [{scope: /projects/other}]\n",
		brainSyncProject + "outputs: {agents_md: '../AGENTS.md'}\n",
		brainSyncProject + "outputs: {path_rules: .git/hooks}\n",
		brainSyncProject + "outputs: {agents_md: CLAUDE.local.md}\n",
		brainSyncProject + "budget_lines: 100\n",
		brainSyncProject + "budget_tokens: 0\n",
		brainSyncProject + "budget_tokens: 64001\n",
		brainSyncProject + "budget_tokens: '4000'\n",
		brainSyncProject + "include: [{scpoe: /company}]\n",
		brainSyncProject + "include: [{scope: /me}]\n",
		brainSyncProject + "include: [{scope: true}]\n",
		brainSyncProject + "---\nversion: 1\n",
	} {
		brainFile(t, root, ".brain.yaml", cfg)
		brainExecute(t, env, "", exit.Usage, "sync", "--check")
	}

	brainFile(t, root, ".brain.yaml", brainSyncConfig)

	if err := os.Symlink(filepath.Join(outside, "AGENTS.md"), filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.Usage, "sync", "--check")

	if requests.Load() != 0 || brainRead(t, outside, "AGENTS.md") != "outside" {
		t.Fatal("invalid paths reached the service or changed files outside the checkout")
	}

	if err := os.Remove(filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	brainExecute(t, env, "", exit.Failure, "sync")
	brainMissing(t, root, "AGENTS.md")
	brainMissing(t, outside, "outside.md")
}

func TestBrainSyncPersonalOutputMustBeIgnored(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Mode      string          `json:"mode"`
			Committed json.RawMessage `json:"committed_selection"`
		}

		if sonic.ConfigDefault.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("unreadable render request")
		}

		w.Header().Set("Content-Type", "application/json")

		if req.Mode == "personal" {
			if string(req.Committed) != "{}" {
				t.Error("personal render omitted the empty committed selection")
			}

			fmt.Fprint(
				w,
				`{"resolution_etag":"local","agents_md":"","files":[],"rules":[],"personal_md":"only for me"}`,
			)

			return
		}

		fmt.Fprint(w, `{"resolution_etag":"committed","agents_md":"shared","files":[],"rules":[]}`)
	})
	root := brainCheckout(t, &env)
	brainFile(t, root, ".brain.yaml", brainSyncProject)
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
