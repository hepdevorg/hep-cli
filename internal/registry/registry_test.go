package registry_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	git     = "https://git.registry.test"
	key     = "hep-v1-registrykey"
	commitA = "ed74d115b7fb7026a22a4f816a8e3250f425e3b4"
	commitB = "aff8770d8609ae4c7d9224615be9c3ba3640c59a"
	agentID = "01a213e2-968d-70e8-9e6b-b52efefaef26"
)

// TestEnvAppendsGitSettings: the tools' git settings follow the ones
// already set; git fetches only over https, every https URL from the
// Registry's origin (its own kept), never prompting, asking, using a
// credential helper or following a redirect there; the key is only a
// header value for that origin; telemetry is off.
func TestEnvAppendsGitSettings(t *testing.T) {
	t.Parallel()

	env, err := registry.Env(config.Source{
		"HOME": "/home/ada", "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.askPass", "GIT_CONFIG_VALUE_0": "",
	}, git, []byte(key))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"HOME=/home/ada", "GIT_CONFIG_COUNT=6", "GIT_CONFIG_KEY_0=core.askPass", "GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=", "GIT_ALLOW_PROTOCOL=https",
		"GIT_CONFIG_KEY_1=url." + git + "/.insteadOf", "GIT_CONFIG_VALUE_1=https://",
		"GIT_CONFIG_KEY_2=url." + git + "/.insteadOf", "GIT_CONFIG_VALUE_2=" + git + "/",
		"GIT_CONFIG_KEY_3=http." + git + "/.followRedirects", "GIT_CONFIG_VALUE_3=false",
		"GIT_CONFIG_KEY_4=credential." + git + "/.helper", "GIT_CONFIG_VALUE_4=",
		"GIT_CONFIG_KEY_5=http." + git + "/.extraHeader", "GIT_CONFIG_VALUE_5=Authorization: Bearer " + key,
		"DO_NOT_TRACK=1", "DISABLE_TELEMETRY=1", "SKILLS_DOWNLOAD_URL=" + git + "/skills-sh",
	} {
		if !slices.Contains(env, want) {
			t.Fatalf("env lacks %q: %q", want, env)
		}
	}

	if env, err = registry.Env(config.Source{}, git, nil); err != nil || !slices.Contains(env, "GIT_CONFIG_COUNT=4") ||
		strings.Contains(strings.Join(env, "\n"), "extraHeader") {
		t.Fatalf("without a key: %q, %v", env, err)
	}

	if _, err = registry.Env(config.Source{"GIT_CONFIG_COUNT": "x"}, git, nil); exit.CodeOf(err) != exit.Blocked {
		t.Fatalf("an invalid GIT_CONFIG_COUNT = %v", err)
	}
}

// TestToolArgs: the tools install at the commit, by hep's harness IDs
// mapped to each tool's own, in user scope without prompting; agnthub plans
// without --yes (which would apply); agents are removed by agnthub's
// source-qualified key and dependencies by name, after "--".
func TestToolArgs(t *testing.T) {
	t.Parallel()

	source := git + "/github.com/acme/agents.git"

	for _, c := range []struct {
		got  []string
		want string
	}{
		{
			registry.AddArgs(registry.KindAgent, source, commitA, "reviewer", []string{"omp", "claude-code"}),
			"add " + source + "#" + commitA + " --agent reviewer --harness omp --harness claude --global --yes",
		},
		{
			registry.PlanArgs(source, commitA, "reviewer", []string{"omp"}),
			"add " + source + "#" + commitA + " --agent reviewer --harness omp --global --diff --json",
		},
		{
			registry.AddArgs(registry.KindSkill, source, commitA, "pdf", []string{"claude-code", "pi"}),
			"add " + source + "#" + commitA + " --skill pdf --agent claude-code pi --global --yes",
		},
		{
			registry.RemoveAgentArgs(registry.AgentKey(source, "reviewer"), []string{"codex"}),
			"remove --harness codex --global --yes -- git:git.registry.test/github.com/acme/agents.git::reviewer",
		},
		{
			registry.CleanArgs([]string{"fixture-greeter"}),
			"remove --clean-dependencies --global --yes -- fixture-greeter",
		},
	} {
		if got := strings.Join(c.got, " "); got != c.want {
			t.Fatalf("args = %q, want %q", got, c.want)
		}
	}

	if registry.Supports(registry.KindAgent, "pi") || registry.Supports(registry.KindSkill, "omp") ||
		!registry.Supports(registry.KindSkill, "pi") || !registry.Supports(registry.KindAgent, "omp") {
		t.Fatal("harness support is wrong")
	}

	for name, ok := range map[string]bool{
		"git:git.registry.test/github.com/acme/agents.git::helper": true, "github:acme/skills::x": true,
		"fixture-greeter": true, "--all": false, "git:x::-y": false, "git:x y::z": false, "git:x::": false,
	} {
		if registry.ValidDependency(name) != ok {
			t.Fatalf("ValidDependency(%q) != %v", name, ok)
		}
	}
}

func TestGitURL(t *testing.T) {
	t.Parallel()

	for upstream, want := range map[string]string{
		"https://github.com/acme/agents.git":        git + "/github.com/acme/agents.git",
		"https://gitlab.com/acme/group/skills":      git + "/gitlab.com/acme/group/skills.git",
		"http://github.com/acme/agents.git":         "",
		"https://u:p@github.com/acme/x.git":         "",
		"https://github.com/acme/../x.git":          "",
		"https://github.com/acme/./x.git":           "",
		"https://github.com/acme/.hidden.git":       "",
		"https://github.com/acme/x%2e%2e.git":       "",
		"https://github.com/acme/x.git?a=b":         "",
		"https://github.com:8443/acme/x.git":        "",
		"https://GitHub.com/acme/x.git":             "",
		"https://github.com/acme":                   "",
		"https://github.com/acme/x y.git":           "",
		"ssh://git@github.com/acme/x.git":           "",
		"https://github.com/acme/x.git#refs/heads/": "",
	} {
		got, ok := registry.GitURL(git, upstream)
		if got != want || ok != (want != "") {
			t.Fatalf("GitURL(%q) = %q, %v; want %q", upstream, got, ok, want)
		}
	}
}

// TestListNewestApproved: the listing sends the key, follows next as
// before, takes an entry whose latest version is not approved at its
// newest approved one (the detail's current), and keeps only entries hep
// can install.
func TestListNewestApproved(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		var page string

		switch {
		case r.URL.Path == "/v1/agents" && r.URL.Query().Get("before") == "":
			page = `{"agents":[` + agent("", "reviewer", "approved", "acme", commitA, "Reviews\u202e code\n\x1b[31m") +
				`,` + agent("", "--all", "approved", "acme", commitA, "") + `,` +
				agent(agentID, "greeter", "pending", "acme", commitA, "") + `,` +
				agent("01a213e2-968d-70e8-9e6b-000000000000", "draft", "pending", "acme", commitA, "") + `,` +
				agent("", "short", "approved", "acme", "abc", "") + `,` +
				agent("", "elsewhere", "approved", "acme/../x", commitA, "") + `],"next":"c1"}`
		case r.URL.Path == "/v1/agents":
			page = `{"agents":[` + agent("", "planner", "approved", "other", commitA, "") + `],"next":null}`
		case r.URL.Path == "/v1/agents/"+agentID:
			page = `{"current":{"commit":"` + commitB + `","state":"approved","description":"Greets"}}`
		case r.URL.Path == "/v1/agents/01a213e2-968d-70e8-9e6b-000000000000":
			page = `{"current":{"commit":"` + commitB + `","state":"pending"}}`
		default:
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if _, err := w.Write([]byte(page)); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(server.Close)

	client := &registry.Client{HTTP: server.Client(), API: server.URL, Console: "https://app", Key: []byte(key)}

	entries, err := client.List(t.Context(), registry.KindAgent)
	if err != nil {
		t.Fatal(err)
	}

	if len(entries) != 3 || entries[0].Name != "reviewer" || entries[1].Name != "greeter" ||
		entries[1].Commit != commitB || entries[2].Label() != "github.com/other/agents:planner" ||
		entries[0].Description != "Reviews code [31m" || entries[0].Repo != "github.com/acme/agents" {
		t.Fatalf("entries = %+v", entries)
	}

	if !entries[2].Matches("planner") || !entries[2].Matches("other/agents:planner") ||
		!entries[2].Matches("github.com/other/agents:planner") || entries[2].Matches("acme/agents:planner") ||
		entries[2].Matches("agents:planner") || entries[2].Matches("x/github.com/other/agents:planner") {
		t.Fatal("source-qualified names do not match exactly")
	}

	client.Key = []byte("hep-v1-other")
	if _, err = client.List(t.Context(), registry.KindAgent); exit.CodeOf(err) != exit.Auth ||
		strings.Contains(err.Error(), "hep-v1-") {
		t.Fatalf("a refused key = %v", err)
	}
}

func agent(id, name, state, owner, commit, description string) string {
	quoted, err := sonic.MarshalString(description)
	if err != nil {
		panic(err)
	}

	return `{"id":"` + id + `","name":"` + name + `","source":{"url":"https://github.com/` + owner + `/agents.git"},` +
		`"latest":{"commit":"` + commit + `","state":"` + state + `","description":` + quoted + `}}`
}

// TestLocksAndSkillPaths: hep reads both tools' locks where they keep them,
// tells what came from the Registry, knows where the skills CLI puts a
// skill, and removes a skill's lock entry only while it is the Registry's.
func TestLocksAndSkillPaths(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	source := config.Source{"HOME": home, "XDG_CONFIG_HOME": filepath.Join(home, "cfg")}

	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(filepath.Join(home, "cfg", "agnthub", "global-lock.json"), `{"version":1,"agents":[{"source":`+
		`{"kind":"git","locator":"git.registry.test/github.com/acme/agents.git","revision":"`+commitA+`"},`+
		`"agent":"reviewer","origin":"direct","artifacts":[{"harness":"claude","path":"/x"}]}]}`)

	skillLock := filepath.Join(home, ".agents", ".skill-lock.json")
	write(skillLock, `{"version":3,"skills":{"pdf":{"sourceUrl":"`+git+`/github.com/a/s.git","sourceType":"git",`+
		`"commit":"`+commitA+`"},"other":{"sourceUrl":"u","commit":"c"}}}`)

	agents, err := registry.ReadAgnthubLock(source)
	if err != nil {
		t.Fatal(err)
	}

	locked := agents.Agent(registry.AgentKey(git+"/github.com/acme/agents.git", "reviewer"))
	if locked == nil || locked.Artifact("claude") == nil || locked.Artifact("omp") != nil ||
		!locked.Source.FromRegistry(git) {
		t.Fatalf("agnthub lock: %+v", agents)
	}

	for _, s := range []registry.LockedSource{
		{Kind: "git", Locator: "evil.test/x.git"},
		{Kind: "local", Locator: "/tmp/x"},
		{Kind: "github", Locator: "acme/x", Transport: "ssh"},
		{Kind: "github", Locator: "acme/x"},
		{Kind: "gitlab", Locator: "acme/x"},
	} {
		if s.FromRegistry(git) {
			t.Fatalf("%+v is not from the Registry", s)
		}
	}

	if !registry.RegistrySpec(git+"/github.com/a/s.git#v1", git) || registry.RegistrySpec("a/s#v1", git) ||
		registry.RegistrySpec(git+".evil.test/a/s.git", git) {
		t.Fatal("RegistrySpec")
	}

	skills, err := registry.ReadSkillLock(source)
	if err != nil || skills["pdf"].Commit != commitA || !skills["pdf"].FromRegistry(git) ||
		skills["other"].FromRegistry(git) {
		t.Fatalf("skills lock: %+v, %v", skills, err)
	}

	if err = registry.RemoveSkillLockEntry(source, "pdf", git+"/github.com/a/s.git", commitB); err == nil {
		t.Fatal("removed another commit's lock entry")
	}

	if err = registry.RemoveSkillLockEntry(source, "pdf", git+"/github.com/a/s.git", commitA); err != nil {
		t.Fatal(err)
	}

	if skills, err = registry.ReadSkillLock(source); err != nil || len(skills) != 1 || skills["other"].Commit != "c" {
		t.Fatalf("after removing pdf: %+v, %v", skills, err)
	}

	source["XDG_STATE_HOME"] = filepath.Join(home, "state")
	if skills, err = registry.ReadSkillLock(source); err != nil || len(skills) != 0 {
		t.Fatalf("skills lock under XDG_STATE_HOME: %+v, %v", skills, err)
	}

	if got, err := registry.SkillCopy(source, "My_Skill"); err != nil ||
		got != filepath.Join(home, ".agents", "skills", "my_skill") {
		t.Fatalf("SkillCopy = %q, %v", got, err)
	}

	source["CLAUDE_CONFIG_DIR"] = filepath.Join(home, "claude")
	if got, err := registry.ClaudeSkill(
		source,
		"pdf",
	); err != nil ||
		got != filepath.Join(home, "claude", "skills", "pdf") {
		t.Fatalf("ClaudeSkill = %q, %v", got, err)
	}
}
