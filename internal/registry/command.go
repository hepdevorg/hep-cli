package registry

import (
	"net/url"
	"regexp"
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

// AgnthubHarness is agnthub's ID of the hep harness.
func AgnthubHarness(harness string) string { return agentHarnesses[harness] }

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

// RemoveArgs are the tool arguments that remove name, from source, from
// harnesses. An agent is named by its agnthub key (source and name), so
// another source's agent of the same name is never touched; the skills CLI
// keys skills by name alone, so callers check its lock first.
func RemoveArgs(kind, source, name string, harnesses []string) []string {
	if kind == KindAgent {
		args := []string{"remove", AgentKey(source, name)}
		for _, h := range harnesses {
			args = append(args, "--harness", agentHarnesses[h])
		}

		return append(args, "--global", "--yes")
	}

	return RemoveSkillArgs(name, SkillAgents(harnesses))
}

// SkillAgents are the skills CLI's --agent values of hep harnesses.
func SkillAgents(harnesses []string) []string {
	agents := make([]string, 0, len(harnesses))
	for _, h := range harnesses {
		agents = append(agents, skillAgents[h])
	}

	return agents
}

// RemoveSkillArgs are the skills CLI's arguments that remove name from the
// agents (never none: without --agent the CLI removes it everywhere).
func RemoveSkillArgs(name string, agents []string) []string {
	args := append([]string{"remove", name, "--agent"}, agents...)

	return append(args, "--global", "--yes")
}

// sharedSkillAgents are the skills CLI 1.9.0 agents that, in user scope,
// read the shared ~/.agents/skills (its "universal" agents that read the
// canonical copy globally), by display name.
var sharedSkillAgents = map[string]string{
	"Amp": "amp", "Cline": "cline", "Codex": "codex", "Cursor": "cursor", "Deep Agents": "deepagents",
	"Dexto": "dexto", "Droid": "droid", "Firebender": "firebender", "fx": "fx", "Gemini CLI": "gemini-cli",
	"GitHub Copilot": "github-copilot", "Kilo Code": "kilo", "Kimi Code CLI": "kimi-code-cli", "Loaf": "loaf",
	"OpenCode": "opencode", "Pi": "pi", "Replit": "replit", "Sarvam Code": "sarvam-code", "Warp": "warp",
	"Zed": "zed", "PromptScript": "promptscript", "Universal": "universal",
}

// SharedSkillAgent is the skills CLI ID of the agent display (as `skills
// list` names it) when it reads the shared ~/.agents/skills directly.
func SharedSkillAgent(display string) (string, bool) {
	id, ok := sharedSkillAgents[display]

	return id, ok
}

// SharesSkills reports whether hep's harness reads its user-scope skills
// from the shared ~/.agents/skills (all but Claude Code), where the skills
// CLI keeps one copy for every agent.
func SharesSkills(harness string) bool { return harness != "claude-code" }

// CleanArgs are agnthub's arguments that remove the named dependencies
// where agnthub installed them, they are unchanged and nothing still
// requires them.
func CleanArgs(names []string) []string {
	args := append([]string{"remove", "--clean-dependencies"}, names...)

	return append(args, "--global", "--yes")
}

var (
	hostName    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	pathSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)
)

// repoPath is upstream's host and repository path without ".git"
// (github.com/acme/agents) for an https URL hep can fetch through the
// Registry: a plain host, two or more plain path segments.
func repoPath(upstream string) (string, bool) {
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Opaque != "" || u.RawPath != "" || strings.Contains(upstream, "%") || !hostName.MatchString(u.Host) {
		return "", false
	}

	segments := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(segments) < 2 {
		return "", false
	}

	for _, segment := range segments {
		if !pathSegment.MatchString(segment) || strings.Contains(segment, "..") {
			return "", false
		}
	}

	return u.Host + "/" + strings.Join(segments, "/"), true
}

// GitURL is the Registry's git URL of upstream, an approved source's
// https URL: <git>/<host>/<path>.git, which the Registry serves at the
// approved commits.
func GitURL(git, upstream string) (string, bool) {
	repo, ok := repoPath(upstream)
	if !ok {
		return "", false
	}

	return git + "/" + repo + ".git", true
}

// AgentKey is agnthub's key of the agent name installed from source.
func AgentKey(source, name string) string {
	return "git:" + strings.TrimPrefix(source, "https://") + "::" + name
}

// Env is the tools' environment: source with telemetry off, git never
// prompting, the skills CLI's download fast path at the Registry, and git
// sending GitHub and GitLab HTTPS URLs to the Registry's git origin, with key
// as the bearer to that origin only (nil sends none), no credential helper
// and no redirect there. Git's settings are appended after any
// GIT_CONFIG_COUNT entries already set; the key is never an argument.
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
		{"http." + git + "/.followRedirects", "false"},
		{"credential." + git + "/.helper", ""},
	}
	if key != nil {
		settings = append(settings, [2]string{"http." + git + "/.extraHeader", "Authorization: Bearer " + string(key)})
	}

	extra := map[string]string{
		"DO_NOT_TRACK": "1", "DISABLE_TELEMETRY": "1", "GIT_TERMINAL_PROMPT": "0",
		"SKILLS_DOWNLOAD_URL": git + "/skills-sh", "GIT_CONFIG_COUNT": strconv.Itoa(base + len(settings)),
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
