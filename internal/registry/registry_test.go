package registry_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

const (
	git     = "https://git.registry.test"
	key     = "hep-v1-registrykey"
	commitA = "ed74d115b7fb7026a22a4f816a8e3250f425e3b4"
)

// TestEnvAppendsGitSettings: the tools' git settings follow the ones
// already set, the key is only a header value for the Registry's origin,
// and telemetry is off.
func TestEnvAppendsGitSettings(t *testing.T) {
	t.Parallel()

	env, err := registry.Env(config.Source{
		"HOME": "/home/ada", "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.askPass", "GIT_CONFIG_VALUE_0": "",
	}, git, []byte(key))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"HOME=/home/ada", "GIT_CONFIG_COUNT=4", "GIT_CONFIG_KEY_0=core.askPass",
		"GIT_CONFIG_KEY_1=url." + git + "/github.com/.insteadOf", "GIT_CONFIG_VALUE_1=https://github.com/",
		"GIT_CONFIG_KEY_2=url." + git + "/gitlab.com/.insteadOf", "GIT_CONFIG_VALUE_2=https://gitlab.com/",
		"GIT_CONFIG_KEY_3=http." + git + "/.extraHeader", "GIT_CONFIG_VALUE_3=Authorization: Bearer " + key,
		"DO_NOT_TRACK=1", "DISABLE_TELEMETRY=1", "SKILLS_DOWNLOAD_URL=" + git + "/skills-sh",
	} {
		if !slices.Contains(env, want) {
			t.Fatalf("env lacks %q: %q", want, env)
		}
	}

	if env, err = registry.Env(config.Source{}, git, nil); err != nil || !slices.Contains(env, "GIT_CONFIG_COUNT=2") ||
		strings.Contains(strings.Join(env, "\n"), "extraHeader") {
		t.Fatalf("without a key: %q, %v", env, err)
	}

	if _, err = registry.Env(config.Source{"GIT_CONFIG_COUNT": "x"}, git, nil); exit.CodeOf(err) != exit.Blocked {
		t.Fatalf("an invalid GIT_CONFIG_COUNT = %v", err)
	}
}

// TestToolArgs: the tools install at the commit, by hep's harness IDs
// mapped to each tool's own, in user scope without prompting; a skill's
// last removal names no agent.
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
			registry.AddArgs(registry.KindSkill, source, commitA, "pdf", []string{"claude-code", "pi"}),
			"add " + source + "#" + commitA + " --skill pdf --agent claude-code pi --global --yes",
		},
		{
			registry.RemoveArgs(registry.KindAgent, "reviewer", []string{"codex"}),
			"remove reviewer --harness codex --global --yes",
		},
		{registry.RemoveArgs(registry.KindSkill, "pdf", []string{"pi"}), "remove pdf --agent pi --global --yes"},
		{registry.RemoveArgs(registry.KindSkill, "pdf", nil), "remove pdf --global --yes"},
	} {
		if got := strings.Join(c.got, " "); got != c.want {
			t.Fatalf("args = %q, want %q", got, c.want)
		}
	}

	if registry.Supports(registry.KindAgent, "pi") || registry.Supports(registry.KindSkill, "omp") ||
		!registry.Supports(registry.KindSkill, "pi") || !registry.Supports(registry.KindAgent, "omp") {
		t.Fatal("harness support is wrong")
	}
}

func TestGitURL(t *testing.T) {
	t.Parallel()

	for upstream, want := range map[string]string{
		"https://github.com/acme/agents.git": git + "/github.com/acme/agents.git",
		"https://gitlab.com/acme/skills":     git + "/gitlab.com/acme/skills.git",
		"http://github.com/acme/agents.git":  "",
		"https://u:p@github.com/acme/x.git":  "",
		"https://github.com/acme/../x.git":   "",
		"https://github.com/acme/x.git?a=b":  "",
		"ssh://git@github.com/acme/x.git":    "",
	} {
		got, ok := registry.GitURL(git, upstream)
		if got != want || ok != (want != "") {
			t.Fatalf("GitURL(%q) = %q, %v; want %q", upstream, got, ok, want)
		}
	}
}

// TestListFollowsPages: the listing sends the key, follows next as before,
// and keeps only approved entries hep can install.
func TestListFollowsPages(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if r.URL.Path != "/v1/agents" || r.URL.Query().Get("state") != "approved" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		page := `{"agents":[` + agent("reviewer", "approved", commitA, "Reviews\u202e code\n\x1b[31m") + `,` +
			agent("--all", "approved", commitA, "") + `,` + agent("draft", "pending", commitA, "") + `,` +
			agent("short", "approved", "abc", "") + `],"next":"c1"}`
		if r.URL.Query().Get("before") == "c1" {
			page = `{"agents":[` + agent("planner", "approved", commitA, "") + `],"next":null}`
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

	if len(entries) != 2 || entries[0].Name != "reviewer" || entries[1].Name != "planner" ||
		entries[0].Description != "Reviews code [31m" || entries[0].Commit != commitA ||
		entries[0].Source != "https://github.com/acme/agents.git" {
		t.Fatalf("entries = %+v", entries)
	}

	client.Key = []byte("hep-v1-other")
	if _, err = client.List(t.Context(), registry.KindAgent); exit.CodeOf(err) != exit.Auth ||
		strings.Contains(err.Error(), "hep-v1-") {
		t.Fatalf("a refused key = %v", err)
	}
}

func agent(name, state, commit, description string) string {
	return `{"name":"` + name + `","state":"` + state + `","source":{"url":"https://github.com/acme/agents.git"},` +
		`"latest":{"commit":"` + commit + `","description":` + quote(description) + `}}`
}

func quote(s string) string {
	var b strings.Builder

	b.WriteByte('"')

	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r < 0x20:
			b.WriteString(`\u00` + string("0123456789abcdef"[r>>4]) + string("0123456789abcdef"[r&15]))
		default:
			b.WriteRune(r)
		}
	}

	b.WriteByte('"')

	return b.String()
}
