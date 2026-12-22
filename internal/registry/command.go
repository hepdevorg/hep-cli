package registry

import (
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Package kinds: agnthub installs agents, the skills CLI skills.
const (
	KindAgent = "agent"
	KindSkill = gateway.PackageSkill
)

// agentHarnesses are agnthub's --harness values by hep harness ID. Not
// Cursor: its CLI does not read the user agents agnthub writes, only its
// editor does.
var agentHarnesses = map[string]string{
	"omp": "omp", "claude-code": "claude", "codex": "codex", "opencode": "opencode", "copilot": "copilot",
}

// skillAgents are the skills CLI's --agent values by hep harness ID. It does not
// know omp, which reads the shared copy that "universal" makes.
var skillAgents = map[string]string{
	"claude-code": "claude-code", "codex": "codex", "opencode": "opencode", "pi": "pi", "copilot": "github-copilot",
	"omp": universalAgent, "cursor": "cursor", "hermes": "hermes-agent", "openclaw": "openclaw",
}

// universalAgent is the skills CLI's agent for the shared copy alone
// (~/.agents/skills).
const universalAgent = "universal"

func targets(kind string) map[string]string {
	if kind == KindAgent {
		return agentHarnesses
	}

	return skillAgents
}

// Supports reports whether kind's tool installs into the hep harness (an ID
// or an install target such as "omp:work").
func Supports(kind, harness string) bool {
	id, _ := gateway.ParseTarget(harness)
	_, ok := targets(kind)[id]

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

// AgnthubHarness is agnthub's ID of the hep harness (an ID or a target).
func AgnthubHarness(harness string) string {
	id, _ := gateway.ParseTarget(harness)

	return agentHarnesses[id]
}

// agentHarnessArgs are agnthub's --harness flags for hep's install targets,
// and the --extra that binds an omp target's profile (agnthub binds one per
// run: AgentRuns).
func agentHarnessArgs(harnesses []string) []string {
	args := make([]string, 0, 2*len(harnesses)+2)

	var extras []string

	for _, target := range harnesses {
		args = append(args, "--harness", AgnthubHarness(target))

		if _, profile := gateway.ParseTarget(target); profile != "" {
			extras = append(extras, "--extra", "omp.profile="+profile)
		}
	}

	return append(args, extras...)
}

// AgentRuns splits hep's install targets into agnthub runs: agnthub binds
// one omp profile per run, so each omp profile after the first runs alone;
// the other harnesses go with the first run.
func AgentRuns(harnesses []string) [][]string {
	var (
		runs  [][]string
		first []string
		omp   bool
	)

	for _, target := range harnesses {
		_, profile := gateway.ParseTarget(target)

		switch {
		case profile == "":
			first = append(first, target)
		case !omp:
			first, omp = append(first, target), true
		default:
			runs = append(runs, []string{target})
		}
	}

	if len(first) == 0 {
		return runs
	}

	return append([][]string{first}, runs...)
}

// AddArgs are the tool arguments that install name from source at commit
// into harnesses (hep's install targets; for an agent at most one omp
// profile: AgentRuns), in user scope and without prompting. shared keeps a
// skill's shared copy (~/.agents/skills) when only harnesses with their own
// skills directory (HasOwnSkills) get it. Beside a shared copy a harness that
// takes no links (gateway.OwnSkills.Copies) gets a copy instead; then every
// harness of the run does.
func AddArgs(kind, source, commit, name string, harnesses []string, shared bool) []string {
	ref := source + "#" + commit
	if kind == KindAgent {
		args := append([]string{"add", ref, "--agent", name}, agentHarnessArgs(harnesses)...)

		return append(args, "--global", "--yes")
	}

	args := []string{"add", ref, "--skill", name, "--agent"}

	// Every omp profile has the same agent.
	for _, h := range harnesses {
		id, _ := gateway.ParseTarget(h)
		if agent := skillAgents[id]; !slices.Contains(args[5:], agent) {
			args = append(args, agent)
		}
	}

	if shared && !slices.ContainsFunc(harnesses, func(h string) bool { return !HasOwnSkills(h) }) {
		args = append(args, universalAgent)
	}

	args = append(args, "--global", "--yes")

	if shared && slices.ContainsFunc(harnesses, func(h string) bool {
		own, _ := gateway.LookupOwnSkills(h)

		return own.Copies
	}) {
		args = append(args, "--copy")
	}

	return args
}

// PlanArgs are agnthub's arguments that plan an agent's install without
// writing anything: the planned files and skills, as JSON. Never with
// --yes, which makes --diff apply the plan.
func PlanArgs(source, commit, name string, harnesses []string) []string {
	args := append([]string{"add", source + "#" + commit, "--agent", name}, agentHarnessArgs(harnesses)...)

	return append(args, "--global", "--diff", "--json")
}

// RemoveAgentArgs are agnthub's arguments that remove the agent with key
// (its source and name: another source's agent of the same name is never
// touched) from harnesses (at most one omp profile: AgentRuns); the key goes
// after "--".
func RemoveAgentArgs(key string, harnesses []string) []string {
	args := append([]string{"remove"}, agentHarnessArgs(harnesses)...)

	return append(args, "--global", "--yes", "--", key)
}

// CleanArgs are agnthub's arguments that remove the named dependencies
// where agnthub installed them, they are unchanged and nothing still
// requires them, in harnesses (none: every one; at most one omp profile, which
// binds the cleanup: AgentRuns); the names go after "--".
func CleanArgs(names, harnesses []string) []string {
	args := append([]string{"remove", "--clean-dependencies"}, agentHarnessArgs(harnesses)...)

	return append(append(args, "--global", "--yes", "--"), names...)
}

var (
	hostName    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	pathSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$`)
	// dependencyKey is an agent in agnthub's lock by key: a source kind
	// (git, github, gitlab, local…), its locator and a plain name.
	dependencyKey = regexp.MustCompile(`^[a-z]{2,16}:[A-Za-z0-9._/:@-]+::[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// ValidDependency reports whether name, read from agnthub's lock, is a
// dependency hep passes to agnthub: an agent key or a skill name.
func ValidDependency(name string) bool { return dependencyKey.MatchString(name) || ValidName(name) }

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

// Env is the tools' environment: source with telemetry off and git fetching
// only from the Registry. Git reads no global or system configuration and
// only hep's GIT_CONFIG_* settings (a rewrite of the user's could win over
// hep's); every https, http, git, ssh and file URL is rewritten to the
// Registry's git origin (which keeps its own URLs), SSH cannot run, no
// submodule is active, with key as the bearer to that origin only (nil
// sends none), no credential helper, no askpass, no prompt and no redirect.
// The skills CLI's download fast path is the Registry's too. The key is
// never an argument.
func Env(source config.Source, git string, key []byte) []string {
	settings := [][2]string{
		{"url." + git + "/.insteadOf", "https://"},
		{"url." + git + "/.insteadOf", "http://"},
		{"url." + git + "/.insteadOf", "git://"},
		{"url." + git + "/.insteadOf", "ssh://"},
		{"url." + git + "/.insteadOf", "file://"},
		{"url." + git + "/.insteadOf", git + "/"},
		{"http." + git + "/.followRedirects", "false"},
		{"credential." + git + "/.helper", ""},
		{"submodule.active", ":(exclude,top)*"},
	}
	if key != nil {
		settings = append(settings, [2]string{"http." + git + "/.extraHeader", "Authorization: Bearer " + string(key)})
	}

	extra := map[string]string{
		"DO_NOT_TRACK": "1", "DISABLE_TELEMETRY": "1", "GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": "",
		"GIT_ALLOW_PROTOCOL": "https", "SKILLS_DOWNLOAD_URL": git + "/skills-sh",
		"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_SSH_COMMAND": "false",
		"GIT_SSH": "false", "GIT_CONFIG_PARAMETERS": "", "GIT_CONFIG_COUNT": strconv.Itoa(len(settings)),
	}

	for i, setting := range settings {
		n := strconv.Itoa(i)
		extra["GIT_CONFIG_KEY_"+n], extra["GIT_CONFIG_VALUE_"+n] = setting[0], setting[1]
	}

	return Environ(source, extra)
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
