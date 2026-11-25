package registry

import (
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Package kinds: agnthub installs agents, the skills CLI skills.
const (
	KindAgent = "agent"
	KindSkill = "skill"
)

// agentHarnesses are agnthub's --harness values by hep harness ID.
var agentHarnesses = map[string]string{"omp": "omp", "claude-code": "claude", "codex": "codex", "opencode": "opencode"}

// skillAgents are the skills CLI's --agent values by hep harness ID.
var skillAgents = map[string]string{"claude-code": "claude-code", "codex": "codex", "opencode": "opencode", "pi": "pi"}

func targets(kind string) map[string]string {
	if kind == KindAgent {
		return agentHarnesses
	}

	return skillAgents
}

// Supports reports whether kind's tool installs into the hep harness.
func Supports(kind, harness string) bool {
	_, ok := targets(kind)[harness]

	return ok
}

// SupportedHarnesses lists the hep harness IDs kind's tool installs into.
func SupportedHarnesses(kind string) []string {
	ids := make([]string, 0, len(targets(kind)))
	for id := range targets(kind) {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	return ids
}

// AddArgs are the tool arguments that install name from source at commit
// into harnesses (hep IDs), in user scope and without prompting.
func AddArgs(kind, source, commit, name string, harnesses []string) []string {
	ref := source + "#" + commit
	if kind == KindAgent {
		args := []string{"add", ref, "--agent", name}
		for _, h := range harnesses {
			args = append(args, "--harness", agentHarnesses[h])
		}

		return append(args, "--global", "--yes")
	}

	args := []string{"add", ref, "--skill", name, "--agent"}
	for _, h := range harnesses {
		args = append(args, skillAgents[h])
	}

	return append(args, "--global", "--yes")
}

// RemoveArgs are the tool arguments that remove name from harnesses. A
// skill without harnesses goes from every agent, with the skills CLI's
// shared copy (~/.agents/skills, which Pi and Codex read directly) and its
// lock entry: the CLI keeps that copy while any agent it detects could
// still read it.
func RemoveArgs(kind, name string, harnesses []string) []string {
	if kind == KindAgent {
		args := []string{"remove", name}
		for _, h := range harnesses {
			args = append(args, "--harness", agentHarnesses[h])
		}

		return append(args, "--global", "--yes")
	}

	args := []string{"remove", name}
	if len(harnesses) > 0 {
		args = append(args, "--agent")
		for _, h := range harnesses {
			args = append(args, skillAgents[h])
		}
	}

	return append(args, "--global", "--yes")
}

// GitURL is the Registry's git URL of upstream, an approved source's
// https URL: <git>/<host>/<path>.git, which the Registry serves at the
// approved commits.
func GitURL(git, upstream string) (string, bool) {
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || u.Path == "" || strings.Contains(u.Path, "..") {
		return "", false
	}

	repo := strings.Trim(u.Path, "/")
	if !strings.HasSuffix(repo, ".git") {
		repo += ".git"
	}

	return git + "/" + u.Host + "/" + repo, true
}

// Env is the tools' environment: source with telemetry off, the skills
// CLI's download fast path at the Registry, and git sending GitHub and
// GitLab HTTPS URLs to the Registry's git origin, with key as the bearer
// to that origin only (nil sends none). Git's settings are appended after
// any GIT_CONFIG_COUNT entries already set; the key is never an argument.
func Env(source config.Source, git string, key []byte) ([]string, error) {
	base := 0

	if raw, ok := source["GIT_CONFIG_COUNT"]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || n < 0 {
			return nil, exit.New(exit.Blocked, "GIT_CONFIG_COUNT must be a number; fix it or unset it")
		}

		base = n
	}

	settings := [][2]string{
		{"url." + git + "/github.com/.insteadOf", "https://github.com/"},
		{"url." + git + "/gitlab.com/.insteadOf", "https://gitlab.com/"},
	}
	if key != nil {
		settings = append(settings, [2]string{"http." + git + "/.extraHeader", "Authorization: Bearer " + string(key)})
	}

	extra := map[string]string{
		"DO_NOT_TRACK": "1", "DISABLE_TELEMETRY": "1", "SKILLS_DOWNLOAD_URL": git + "/skills-sh",
		"GIT_CONFIG_COUNT": strconv.Itoa(base + len(settings)),
	}

	for i, setting := range settings {
		n := strconv.Itoa(base + i)
		extra["GIT_CONFIG_KEY_"+n], extra["GIT_CONFIG_VALUE_"+n] = setting[0], setting[1]
	}

	return Environ(source, extra), nil
}

// Environ is source with extra set, as NAME=value entries in name order.
func Environ(source config.Source, extra map[string]string) []string {
	merged := make(map[string]string, len(source)+len(extra))
	for name, value := range source {
		merged[name] = value
	}

	for name, value := range extra {
		merged[name] = value
	}

	env := make([]string, 0, len(merged))
	for name, value := range merged {
		env = append(env, name+"="+value)
	}

	slices.Sort(env)

	return env
}
