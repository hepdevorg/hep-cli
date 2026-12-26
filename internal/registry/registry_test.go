package registry_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

// TestEnvIsolatesGit: the tools' git reads only hep's settings and fetches
// only over https, every URL from the
// Registry's origin (its own kept), never prompting, asking, using a
// credential helper, SSH, a submodule, the user's git configuration or
// following a redirect there; the key is only a header value for that
// origin; telemetry is off.
func TestEnvIsolatesGit(t *testing.T) {
	t.Parallel()

	env := registry.Env(config.Source{
		"HOME": "/home/ada", "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "url.ssh://evil/.insteadOf",
		"GIT_CONFIG_VALUE_0": "https://", "GIT_CONFIG_PARAMETERS": "'url.x.insteadof'='https://'",
	}, git, []byte(key))

	for _, want := range []string{
		"HOME=/home/ada", "GIT_CONFIG_COUNT=10", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "GIT_ALLOW_PROTOCOL=https",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_SSH_COMMAND=false", "GIT_SSH=false",
		"GIT_CONFIG_PARAMETERS=",
		"GIT_CONFIG_KEY_0=url." + git + "/.insteadOf", "GIT_CONFIG_VALUE_0=https://",
		"GIT_CONFIG_VALUE_1=http://", "GIT_CONFIG_VALUE_2=git://", "GIT_CONFIG_VALUE_3=ssh://",
		"GIT_CONFIG_VALUE_4=file://",
		"GIT_CONFIG_KEY_5=url." + git + "/.insteadOf", "GIT_CONFIG_VALUE_5=" + git + "/",
		"GIT_CONFIG_KEY_6=http." + git + "/.followRedirects", "GIT_CONFIG_VALUE_6=false",
		"GIT_CONFIG_KEY_7=credential." + git + "/.helper", "GIT_CONFIG_VALUE_7=",
		"GIT_CONFIG_KEY_8=submodule.active", "GIT_CONFIG_VALUE_8=:(exclude,top)*",
		"GIT_CONFIG_KEY_9=http." + git + "/.extraHeader", "GIT_CONFIG_VALUE_9=Authorization: Bearer " + key,
		"DO_NOT_TRACK=1", "DISABLE_TELEMETRY=1", "SKILLS_DOWNLOAD_URL=" + git + "/skills-sh",
	} {
		if !slices.Contains(env, want) {
			t.Fatalf("env lacks %q: %q", want, env)
		}
	}

	if env = registry.Env(config.Source{}, git, nil); !slices.Contains(env, "GIT_CONFIG_COUNT=9") ||
		strings.Contains(strings.Join(env, "\n"), "extraHeader") {
		t.Fatalf("without a key: %q", env)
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
			registry.AddAgentArgs(source, commitA, "reviewer", []string{"omp:default", "claude-code"}),
			"add " + source + "#" + commitA + " --agent reviewer --harness omp --harness claude " +
				"--extra omp.profile=default --global --yes",
		},
		{
			registry.PlanArgs(source, commitA, "reviewer", []string{"omp:work"}),
			"add " + source + "#" + commitA + " --agent reviewer --harness omp --extra omp.profile=work " +
				"--global --diff --json",
		},
		{
			registry.AddSkillArgs(source, commitA, "pdf", []string{"claude-code", registry.UniversalAgent}),
			"add " + source + "#" + commitA + " --skill pdf --agent claude-code universal --global --yes",
		},
		{
			registry.RemoveAgentArgs(registry.AgentKey(source, "reviewer"), []string{"codex"}),
			"remove --harness codex --global --yes -- git:git.registry.test/github.com/acme/agents.git::reviewer",
		},
		{
			registry.RemoveAgentArgs(registry.AgentKey(source, "reviewer"), []string{"omp:work"}),
			"remove --harness omp --extra omp.profile=work --global --yes -- " +
				"git:git.registry.test/github.com/acme/agents.git::reviewer",
		},
		{
			registry.CleanArgs([]string{"fixture-greeter"}, nil),
			"remove --clean-dependencies --global --yes -- fixture-greeter",
		},
		{
			registry.CleanArgs([]string{"fixture-greeter"}, []string{"omp:work"}),
			"remove --clean-dependencies --harness omp --extra omp.profile=work --global --yes -- fixture-greeter",
		},
	} {
		if got := strings.Join(c.got, " "); got != c.want {
			t.Fatalf("args = %q, want %q", got, c.want)
		}
	}

	if registry.Supports(registry.KindAgent, "pi") || registry.Supports(registry.KindAgent, "cursor") ||
		!registry.Supports(registry.KindSkill, "pi") || !registry.Supports(registry.KindAgent, "omp") ||
		!registry.Supports(registry.KindAgent, "omp:work") || !registry.Supports(registry.KindSkill, "omp:work") {
		t.Fatal("harness support is wrong")
	}

	// OpenClaw reads the shared copy; Hermes only when it is configured to.
	for _, c := range []struct {
		harness string
		own     bool
		want    string
	}{
		{"claude-code", true, "claude-code"},
		{"omp:work", false, "universal"},
		{"copilot", false, "github-copilot"},
		{"grok", false, "universal"},
		{"openclaw", false, "universal"},
		{"hermes", true, "hermes-agent"},
		{"hermes", false, "universal"},
	} {
		if got := registry.SkillAgent(c.harness, c.own); got != c.want {
			t.Fatalf("SkillAgent(%q, %v) = %q, want %q", c.harness, c.own, got, c.want)
		}
	}

	// agnthub binds one omp profile per run.
	runs := registry.AgentRuns([]string{"omp:default", "claude-code", "omp:work", "codex", "omp:home"})
	if fmt.Sprint(runs) != "[[omp:default claude-code codex] [omp:work] [omp:home]]" ||
		fmt.Sprint(registry.AgentRuns([]string{"codex"})) != "[[codex]]" {
		t.Fatalf("agent runs = %v", runs)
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

// TestListNewestApproved: the listing sends the credential, follows next
// as before, takes an entry whose latest version is not approved at its
// newest approved one (the detail's current), and keeps only entries hep
// can install. A refused token is replaced once by one not sent before; a
// refused key is not sent again.
func TestListNewestApproved(t *testing.T) {
	t.Parallel()

	var requests atomic.Int64

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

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

	credential := []byte(key)
	client := &registry.Client{
		HTTP: server.Client(), API: server.URL, Holder: "the key", Remedy: "make one",
		Credential: func(context.Context, []byte) ([]byte, error) { return credential, nil },
	}

	entries, err := client.List(t.Context(), registry.KindAgent, notInstalled)
	if err != nil {
		t.Fatal(err)
	}

	// draft has no approved version, and says why.
	if len(entries) != 4 || entries[2].Name != "draft" || entries[2].Commit != "" || entries[2].Refusal == nil ||
		exit.CodeOf(entries[2].Refusal) != exit.Blocked {
		t.Fatalf("entries = %+v", entries)
	}

	entries = slices.Delete(entries, 2, 3)

	if entries[0].Name != "reviewer" || entries[1].Name != "greeter" ||
		entries[1].Commit != commitB || entries[2].Label() != "github.com/other/agents:planner" ||
		entries[0].Description != "Reviews code [31m" || entries[0].Repo != "github.com/acme/agents" {
		t.Fatalf("entries = %+v", entries)
	}

	if !entries[2].Matches("planner") || !entries[2].Matches("other/agents:planner") ||
		!entries[2].Matches("github.com/other/agents:planner") || entries[2].Matches("acme/agents:planner") ||
		entries[2].Matches("agents:planner") || entries[2].Matches("x/github.com/other/agents:planner") {
		t.Fatal("source-qualified names do not match exactly")
	}

	credential = []byte("hep-v1-other")
	before := requests.Load()

	if _, err = client.List(t.Context(), registry.KindAgent, notInstalled); exit.CodeOf(err) != exit.Auth ||
		strings.Contains(err.Error(), "hep-v1-") || requests.Load() != before+1 ||
		!strings.Contains(err.Error(), "refused the key (HTTP 401); make one") {
		t.Fatalf("a refused key = %v, sent %d times", err, requests.Load()-before)
	}

	var rejected []string

	client.Holder = "the token"
	client.Credential = func(_ context.Context, refused []byte) ([]byte, error) {
		if refused == nil {
			return []byte("expired-token"), nil
		}

		rejected = append(rejected, string(refused))

		return []byte(key), nil
	}

	if entries, err = client.List(t.Context(), registry.KindAgent, notInstalled); err != nil || len(entries) != 4 ||
		len(rejected) == 0 || slices.ContainsFunc(rejected, func(r string) bool { return r != "expired-token" }) {
		t.Fatalf("a refused token = %v, %d entries, rejected %q", err, len(entries), rejected)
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

	workAgent := filepath.Join(home, ".omp", "profiles", "work", "agent", "agents", "reviewer.md")
	write(filepath.Join(home, "cfg", "agnthub", "global-lock.json"), `{"version":1,"agents":[{"source":`+
		`{"kind":"git","locator":"git.registry.test/github.com/acme/agents.git","revision":"`+commitA+`"},`+
		`"agent":"reviewer","origin":"direct","artifacts":[{"harness":"claude","path":"/x"},`+
		`{"harness":"omp","path":"`+workAgent+`"}]}]}`)

	skillLock := filepath.Join(home, ".agents", ".skill-lock.json")
	write(skillLock, `{"version":3,"skills":{"pdf":{"sourceUrl":"`+git+`/github.com/a/s.git","sourceType":"git",`+
		`"commit":"`+commitA+`"},"other":{"sourceUrl":"u","commit":"c"}}}`)

	agents, err := registry.ReadAgnthubLock(source)
	if err != nil {
		t.Fatal(err)
	}

	locked := agents.Agent(registry.AgentKey(git+"/github.com/acme/agents.git", "reviewer"))
	if locked == nil || !locked.Source.FromRegistry(git) {
		t.Fatalf("agnthub lock: %+v", agents)
	}

	// An omp profile's file is the one in its agents directory.
	for target, want := range map[string]string{
		"claude-code": "/x", "codex": "", "omp:work": workAgent, "omp:default": "", "omp:home": "",
	} {
		artifact, err := locked.Artifact(source, target)
		if err != nil || (artifact == nil) != (want == "") || artifact != nil && artifact.Path != want {
			t.Fatalf("artifact for %s = %+v, %v; want %q", target, artifact, err, want)
		}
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
	if got, err := registry.OwnSkill(
		source,
		"claude-code",
		"pdf",
	); err != nil ||
		got != filepath.Join(home, "claude", "skills", "pdf") {
		t.Fatalf("ClaudeSkill = %q, %v", got, err)
	}
}

// TestRemoveSkillLockEntryKeepsALinkedLock: a lock that is a symlink is
// rewritten at its target, and the link stays.
func TestRemoveSkillLockEntryKeepsALinkedLock(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	target := filepath.Join(home, "dotfiles", "skill-lock.json")
	link := filepath.Join(home, ".agents", ".skill-lock.json")

	for _, dir := range []string{filepath.Dir(target), filepath.Dir(link)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(target, []byte(`{"version":3,"skills":{"pdf":{"sourceUrl":"u","sourceType":"git",`+
		`"commit":"`+commitA+`"},"x":{"sourceUrl":"v","commit":"c"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	if err := registry.RemoveSkillLockEntry(config.Source{"HOME": home}, "pdf", "u", commitA); err != nil {
		t.Fatal(err)
	}

	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link was replaced: %v %v", info, err)
	}

	skills, err := registry.ReadSkillLock(config.Source{"HOME": home})
	if stat, statErr := os.Stat(target); err != nil || len(skills) != 1 || statErr != nil ||
		stat.Mode().Perm() != 0o600 {
		t.Fatalf("lock after removal: %+v %v %v", skills, err, statErr)
	}
}

func notInstalled(registry.Entry) int { return 0 }
