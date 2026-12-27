package cli_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// fakeToolEnv makes the test binary act as the fake agnthub or skills CLI
// the fixture's pinned tools run: they keep the tools' locks and place
// files as the real ones do, so hep's checks have something to check.
const fakeToolEnv = "HEP_FAKE_TOOL"

func TestMain(m *testing.M) {
	//nolint:forbidigo // the test binary's own re-exec switch, read before any test runs.
	if tool := os.Getenv(fakeToolEnv); tool != "" {
		os.Exit(runFakeTool(tool, os.Args[1:]))
	}

	// The background process of hep history gets no variable that could say so.
	if len(os.Args) > 1 && os.Args[1] == "history" {
		os.Exit(runHistoryProgram(os.Args[1:]))
	}

	os.Exit(runIsolated(m))
}

// runIsolated runs the tests with HOME and the XDG directories in a
// temporary directory and without the person's HEP_ variables (keys, base
// URLs), so neither a command nor a re-executed test binary can reach the
// person's real configuration or credentials. The test binary's own re-exec
// switches (HEP_TEST_*, HEP_FAKE_*) stay. cli.Env's account home is guarded
// separately (accounthome_guard_test.go).
func runIsolated(m *testing.M) int {
	// No account files: hep cannot tell who is in a group, whoever runs the tests.
	gateway.AccountRoot = "/nonexistent"

	// Below the user cache directory, not the shared temporary directory:
	// hep refuses to trust paths others can write, and fixtures keep their
	// private directories in the (isolated) cache directory.
	base, err := os.UserCacheDir() //nolint:forbidigo // a real directory no other user can write.
	if err != nil {
		return isolationFailed("find the user cache directory", err)
	}

	if err := os.MkdirAll(base, 0o700); err != nil {
		return isolationFailed("create the user cache directory", err)
	}

	home, err := os.MkdirTemp(base, "hep-cli-test-home-")
	if err != nil {
		return isolationFailed("create the test home", err)
	}

	//nolint:forbidigo // clearing the person's variables from the test process before any test runs.
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "HEP_") && !strings.HasPrefix(name, "HEP_TEST_") &&
			!strings.HasPrefix(name, "HEP_FAKE_") {
			//nolint:forbidigo // the test process's own environment, before any test runs.
			if err := os.Unsetenv(name); err != nil {
				return isolationFailed("clear "+name, err)
			}
		}
	}

	for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		//nolint:forbidigo // the test process's own environment, before any test runs.
		if err := os.Setenv(name, filepath.Join(home, strings.ToLower(name))); err != nil {
			return isolationFailed("set "+name, err)
		}
	}

	code := m.Run()
	if err := os.RemoveAll(home); err != nil && code == 0 {
		return isolationFailed("remove the test home", err)
	}

	return code
}

// isolationFailed reports why the package could not run isolated; without
// it the whole package fails with only an exit status.
func isolationFailed(step string, err error) int {
	//nolint:forbidigo // the test binary's own stderr, before or after every test.
	fmt.Fprintf(os.Stderr, "hep-cli tests: could not %s: %v\n", step, err)

	return 1
}

// fakeEnv is the fake tool's environment.
func fakeEnv(name string) string {
	return os.Getenv(name) //nolint:forbidigo // the fake tool's own environment, as a real tool reads it.
}

func runFakeTool(tool string, args []string) int {
	home := fakeEnv("HOME")
	logLine(filepath.Join(home, "tools.log"), tool+" "+strings.Join(args, " "))

	//nolint:forbidigo // the fake tool's own stderr: the real ones greet too.
	fmt.Fprintln(os.Stderr, "\x1b[1mfake "+tool+" banner\x1b[0m")

	var gitConfig []string

	for i := range 16 {
		if key := fakeEnv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i)); key != "" {
			gitConfig = append(gitConfig, key+"="+fakeEnv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)))
		}
	}

	logLine(filepath.Join(home, "tools.env"), strings.Join(append([]string{
		"count=" + fakeEnv("GIT_CONFIG_COUNT"), "prompt=" + fakeEnv("GIT_TERMINAL_PROMPT"),
		"protocol=" + fakeEnv("GIT_ALLOW_PROTOCOL"), "askpass=" + fakeEnv("GIT_ASKPASS"),
		"skills=" + fakeEnv("SKILLS_DOWNLOAD_URL"), "track=" + fakeEnv("DO_NOT_TRACK"),
	}, gitConfig...), "|"))

	var err error
	if tool == "agnthub" {
		err = fakeAgnthub(home, args)
	} else {
		err = fakeSkills(home, args)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err) //nolint:forbidigo // the fake tool's own stderr.

		return 1
	}

	return 0
}

func logLine(path, line string) {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: test home.
	if err != nil {
		panic(err)
	}

	if _, err = file.WriteString(line + "\n"); err != nil {
		panic(err)
	}

	if err = file.Close(); err != nil {
		panic(err)
	}
}

// flagValues are the values after flag up to the next flag.
func flagValues(args []string, flag string) []string {
	var values []string

	for i, arg := range args {
		if arg != flag {
			continue
		}

		for _, value := range args[i+1:] {
			if strings.HasPrefix(value, "-") {
				break
			}

			values = append(values, value)
		}
	}

	return values
}

// positional are the arguments after "--".
func positional(args []string) []string {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[i+1:]
	}

	return nil
}

type fakeAgnthubLock struct {
	Agents  []registry.LockedAgent `json:"agents"`
	Skills  []registry.LockedSkill `json:"skills"`
	Version int                    `json:"version"`
}

// fakeOwnership is agnthub's ownership records,
// <state home>/agnthub/installations.json.
type fakeOwnership struct {
	Records []registry.AgnthubRecord `json:"records"`
	Version int                      `json:"version"`
}

func fakeOwnershipPath(home string) string {
	state := fakeEnv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		state = filepath.Join(home, ".local", "state")
	}

	return filepath.Join(state, "agnthub", "installations.json")
}

// fakeBinding is one agnthub run's harness filter (--harness; none: every
// harness) and the omp profile --extra binds.
type fakeBinding struct {
	profile   string
	harnesses []string
}

// settings are what agnthub records of the binding for harness.
func (b fakeBinding) settings(harness string) map[string]string {
	if harness == "omp" && b.profile != "" {
		return map[string]string{"profile": b.profile}
	}

	return nil
}

func (b fakeBinding) filters(harness string) bool {
	return len(b.harnesses) == 0 || slices.Contains(b.harnesses, harness)
}

// record matches the binding's records of the file at path for harness
// (skill: a skill's directory): with explicit settings only theirs.
func (b fakeBinding) record(harness, path, skill string) func(registry.AgnthubRecord) bool {
	settings := b.settings(harness)

	return func(r registry.AgnthubRecord) bool {
		return r.Path == path && r.Harness == harness && r.Skill == skill &&
			(settings == nil || r.Settings["profile"] == settings["profile"])
	}
}

// selects is agnthub 0.11.0's selection of a locked file: in the harness
// filter and, with explicit settings, recorded with them, wherever it is.
func (b fakeBinding) selects(owned *fakeOwnership, harness, path, skill string) bool {
	return b.filters(harness) && (b.settings(harness) == nil ||
		slices.ContainsFunc(owned.Records, b.record(harness, path, skill)))
}

// unbind drops the binding's records of the file and reports whether it
// has no other binding left, so agnthub deletes it.
func (b fakeBinding) unbind(owned *fakeOwnership, harness, path, skill string) bool {
	owned.Records = slices.DeleteFunc(owned.Records, b.record(harness, path, skill))

	return !slices.ContainsFunc(owned.Records, fakeBinding{}.record(harness, path, skill))
}

// own records the binding's file, replacing its earlier record.
func (b fakeBinding) own(owned *fakeOwnership, harness, path, skill string) {
	settings := b.settings(harness)
	owned.Records = slices.DeleteFunc(owned.Records, func(r registry.AgnthubRecord) bool {
		return r.Path == path && r.Harness == harness && r.Skill == skill &&
			r.Settings["profile"] == settings["profile"]
	})
	owned.Records = append(owned.Records, registry.AgnthubRecord{
		Path: path, Harness: harness, Skill: skill, Settings: settings,
	})
}

func readFakeJSON(path string, into any) error {
	body, err := os.ReadFile(path) //nolint:gosec // G304: the test home.
	if os.IsNotExist(err) {
		return nil
	}

	if err != nil {
		return err
	}

	return sonic.Unmarshal(body, into)
}

func writeFakeJSON(path string, value any) error {
	body, err := sonic.Marshal(value)
	if err != nil {
		return err
	}

	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	return os.WriteFile(path, body, 0o600)
}

func writeFakeFile(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	return os.WriteFile(path, []byte(body), 0o600)
}

// fakeAgnthub plans (--diff --json, refusing files it did not write) and
// installs an agent's file per harness and, for greeter, its skill
// fixture-greeter (as agnthub does through the skill installer, which needs
// a complete skillInstaller), recording each binding as agnthub's ownership
// records do; it removes agents by key and cleans up dependencies nothing
// requires, in what its binding selects. FAKE_AGNTHUB_PLACES_NOTHING makes
// add a no-op, FAKE_AGNTHUB_FAILS makes it fail after writing, and
// FAKE_AGNTHUB_FOREIGN makes it also install a dependency from a local
// directory. FAKE_AGNTHUB_RUNS_INSTALLER makes add also run the configured
// skill installer for greeter's skill, with the source its plan named, or,
// with FAKE_AGNTHUB_RESOLVES_SHORTHAND, a GitHub shorthand it resolved since.
func fakeAgnthub(home string, args []string) error {
	config := filepath.Join(fakeEnv("XDG_CONFIG_HOME"), "agnthub")
	lockPath := filepath.Join(config, "global-lock.json")

	lock := fakeAgnthubLock{Version: 1}
	if err := readFakeJSON(lockPath, &lock); err != nil {
		return err
	}

	owned := fakeOwnership{Version: 1}
	if err := readFakeJSON(fakeOwnershipPath(home), &owned); err != nil {
		return err
	}

	binding := fakeBinding{harnesses: flagValues(args, "--harness")}

	// omp's file is in the profile --extra omp.profile binds (agnthub's
	// default profile without one).
	ompAgent := filepath.Join(home, ".omp", "agent")

	for _, extra := range flagValues(args, "--extra") {
		if profile, ok := strings.CutPrefix(extra, "omp.profile="); ok {
			binding.profile = profile

			if profile != "default" {
				ompAgent = filepath.Join(home, ".omp", "profiles", profile, "agent")
			}
		}
	}

	artifact := func(harness, name string) string {
		return map[string]string{
			"claude":  filepath.Join(home, ".claude", "agents", name+".md"),
			"copilot": filepath.Join(home, ".copilot", "agents", name+".agent.md"),
			"omp":     filepath.Join(ompAgent, "agents", name+".md"),
		}[harness]
	}

	var err error

	switch {
	case args[0] == "add" && slices.Contains(args, "--diff"):
		return fakeAgnthubPlan(home, config, args, lock, artifact)
	case args[0] == "add":
		err = fakeAgnthubAdd(home, config, args, &lock, &owned, binding, artifact)
	case args[1] == "--clean-dependencies":
		err = fakeAgnthubClean(&lock, &owned, binding, positional(args))
	default:
		err = fakeAgnthubRemove(&lock, &owned, binding, positional(args)[0])
	}

	if err != nil {
		return err
	}

	if err = writeFakeJSON(fakeOwnershipPath(home), owned); err != nil {
		return err
	}

	return writeFakeJSON(lockPath, lock)
}

// fakeAgnthubRemove removes, as agnthub, every file of the agent with key
// its binding selects (every one of the binding's records, wherever it
// is): a key it does not have, or has outside the harness filter or the
// explicit binding, is an error.
func fakeAgnthubRemove(lock *fakeAgnthubLock, owned *fakeOwnership, binding fakeBinding, key string) error {
	i := slices.IndexFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Key() == key })
	if i < 0 {
		return fmt.Errorf("agent %q is not installed", key)
	}

	agent := &lock.Agents[i]
	if len(agent.Artifacts) > 0 && !slices.ContainsFunc(agent.Artifacts, func(a registry.LockedArtifact) bool {
		return binding.selects(owned, a.Harness, a.Path, "")
	}) {
		return fmt.Errorf("agent %q has no recorded binding selected", key)
	}

	agent.Artifacts = slices.DeleteFunc(agent.Artifacts, func(a registry.LockedArtifact) bool {
		return binding.selects(owned, a.Harness, a.Path, "") && binding.unbind(owned, a.Harness, a.Path, "") &&
			os.Remove(a.Path) == nil
	})

	if len(agent.Artifacts) == 0 {
		lock.Agents = slices.Delete(lock.Agents, i, i+1)
	}

	return nil
}

// fakeAgnthubClean removes, as agnthub 0.11.0's --clean-dependencies, the
// named dependencies its binding selects: a name it does not have, or has
// only outside the run's harness filter, is an error (one outside the
// explicit binding is left); fixture-greeter stays in a harness while greeter
// does.
func fakeAgnthubClean(lock *fakeAgnthubLock, owned *fakeOwnership, binding fakeBinding, names []string) error {
	for _, name := range names {
		agent := slices.IndexFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Key() == name })

		var harnesses []string

		if agent >= 0 {
			for _, a := range lock.Agents[agent].Artifacts {
				harnesses = append(harnesses, a.Harness)
			}
		}

		for _, s := range lock.Skills {
			if s.Skill == name {
				harnesses = append(harnesses, s.Harnesses...)
			}
		}

		if len(harnesses) == 0 {
			return fmt.Errorf("%q is not an installed dependency", name)
		}

		if !slices.ContainsFunc(harnesses, binding.filters) {
			return fmt.Errorf("%q is not installed for %s", name, strings.Join(binding.harnesses, ", "))
		}
	}

	required := func(harness string) bool {
		return slices.ContainsFunc(lock.Agents, func(a registry.LockedAgent) bool {
			return a.Agent == "greeter" && slices.ContainsFunc(a.Artifacts, func(f registry.LockedArtifact) bool {
				return f.Harness == harness
			})
		})
	}

	for i := range lock.Skills {
		s := &lock.Skills[i]
		if !slices.Contains(names, s.Skill) {
			continue
		}

		s.Harnesses = slices.DeleteFunc(s.Harnesses, func(h string) bool {
			return !required(h) && binding.selects(owned, h, s.Path, s.Skill) &&
				binding.unbind(owned, h, s.Path, s.Skill)
		})
	}

	lock.Skills = slices.DeleteFunc(lock.Skills, func(s registry.LockedSkill) bool {
		return slices.Contains(names, s.Skill) && len(s.Harnesses) == 0 && os.RemoveAll(s.Path) == nil
	})

	for _, name := range names {
		if i := slices.IndexFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Key() == name }); i >= 0 &&
			slices.ContainsFunc(lock.Agents[i].Artifacts, func(a registry.LockedArtifact) bool {
				return binding.selects(owned, a.Harness, a.Path, "")
			}) {
			if err := fakeAgnthubRemove(lock, owned, binding, name); err != nil {
				return err
			}
		}
	}

	return nil
}

func fakeAgnthubPlan(
	home, config string,
	args []string,
	lock fakeAgnthubLock,
	artifact func(string, string) string,
) error {
	name := flagValues(args, "--agent")[0]
	ref, commit, _ := strings.Cut(args[1], "#")
	plan := map[string]any{"status": "planned"}
	source := registry.LockedSource{Kind: "git", Locator: strings.TrimPrefix(ref, "https://"), Revision: commit}

	var items []map[string]any

	for _, harness := range flagValues(args, "--harness") {
		path := artifact(harness, name)
		item := map[string]any{
			"harness": harness, "path": path, "action": "create", "origin": "direct", "agent": name, "source": source,
		}

		if registry.Exists(path) {
			item["action"] = "update"
			if !slices.ContainsFunc(lock.Agents, func(a registry.LockedAgent) bool {
				return slices.ContainsFunc(a.Artifacts, func(f registry.LockedArtifact) bool { return f.Path == path })
			}) {
				item["action"], item["reason"] = "conflict", "existing file is not managed by agnthub"
				plan["status"] = "refused"
			}
		}

		items = append(items, item)
	}

	plan["items"] = items

	if name == "greeter" {
		// agnthub shows a source without its scheme; the configured skill
		// installer's command carries the source the installer gets.
		dep := fakeSkillDep(ref)
		display := strings.TrimPrefix(strings.TrimPrefix(dep, "https://"), "http://")

		command, err := fakeInstallerCommand(config, dep+"#"+skillCommit, "fixture-greeter", "universal")
		if err != nil {
			return err
		}

		path, decision := filepath.Join(home, ".agents", "skills", "fixture-greeter"), "install"
		if slices.Equal(flagValues(args, "--harness"), []string{"claude"}) {
			path = filepath.Join(home, ".claude", "skills", "fixture-greeter")
		}

		if registry.Exists(path) && slices.ContainsFunc(lock.Skills, func(s registry.LockedSkill) bool {
			return s.Skill == "fixture-greeter"
		}) {
			decision = "reuse"
		}

		plan["skills"] = []map[string]any{
			{
				"skill":    "fixture-greeter",
				"path":     path,
				"decision": decision,
				"source":   display + "#v1",
				"target":   "universal",
				"command":  command,
			},
		}
	}

	body, err := sonic.Marshal(plan)
	if err != nil {
		return err
	}

	_, err = os.Stdout.Write(body) //nolint:forbidigo // the fake tool's own stdout.

	return err
}

// fakeInstallerCommand is the command agnthub's configured skill installer
// (else its default) makes for a skill in user scope: every template with
// the values substituted literally. As agnthub, it refuses an installer
// argument with another placeholder than {source}, {skill} and {target}.
func fakeInstallerCommand(config, source, skill, target string) ([]string, error) {
	installer := gateway.SkillInstaller{
		Executable: "npx",
		Args: []string{
			"--yes",
			"skills",
			"add",
			"{source}",
			"--skill",
			"{skill}",
			"--agent",
			"{target}",
			"--yes",
		},
		GlobalArgs: []string{"--global"},
	}

	body, err := os.ReadFile(filepath.Join(config, "config.yaml")) //nolint:gosec // G304: test home.
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}

	var file struct {
		SkillInstaller *gateway.SkillInstaller `yaml:"skillInstaller"`
	}

	if err = yaml.Unmarshal(body, &file); err != nil {
		return nil, err
	}

	if file.SkillInstaller != nil {
		installer = *file.SkillInstaller
	}

	for _, arg := range slices.Concat(installer.Args, installer.ProjectArgs, installer.GlobalArgs) {
		for _, token := range regexp.MustCompile(`\{[A-Za-z_][A-Za-z0-9_.-]*\}`).FindAllString(arg, -1) {
			if token != "{source}" && token != "{skill}" && token != "{target}" {
				return nil, errors.New("invalid agnthub configuration: unknown placeholder " + token)
			}
		}
	}

	values := strings.NewReplacer("{source}", source, "{skill}", skill, "{target}", target)
	command := []string{installer.Executable}

	for _, template := range slices.Concat(installer.Args, installer.GlobalArgs) {
		command = append(command, values.Replace(template))
	}

	return command, nil
}

func fakeAgnthubAdd(
	home, config string,
	args []string,
	lock *fakeAgnthubLock,
	owned *fakeOwnership,
	binding fakeBinding,
	artifact func(string, string) string,
) error {
	ref, commit, _ := strings.Cut(args[1], "#")
	name := flagValues(args, "--agent")[0]

	if err := fakeReceipts(); err != nil {
		return err
	}

	if fakeEnv("FAKE_AGNTHUB_PLACES_NOTHING") == "1" {
		return nil
	}

	// FAKE_AGNTHUB_FAILS_PROFILE fails that omp profile's run before it writes.
	if profile := fakeEnv("FAKE_AGNTHUB_FAILS_PROFILE"); profile != "" &&
		slices.Contains(flagValues(args, "--extra"), "omp.profile="+profile) {
		return errors.New("failed before writing")
	}

	agent := registry.LockedAgent{
		Source: registry.LockedSource{Kind: "git", Locator: strings.TrimPrefix(ref, "https://"), Revision: commit},
		Agent:  name, Origin: "direct",
	}

	// agnthub replaces the artifacts at the paths it writes and keeps the
	// agent's others (another omp profile's).
	if i := slices.IndexFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Key() == agent.Key() }); i >= 0 {
		agent.Artifacts = slices.DeleteFunc(lock.Agents[i].Artifacts, func(a registry.LockedArtifact) bool {
			return slices.ContainsFunc(flagValues(args, "--harness"), func(h string) bool {
				return a.Path == artifact(h, name)
			})
		})
	}

	lock.Agents = slices.DeleteFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Key() == agent.Key() })

	for _, harness := range flagValues(args, "--harness") {
		path := artifact(harness, name)
		if err := writeFakeFile(path, "agent "+name+" at "+commit+"\n"); err != nil {
			return err
		}

		digest, err := registry.FileDigest(path)
		if err != nil {
			return err
		}

		agent.Artifacts = append(agent.Artifacts, registry.LockedArtifact{Harness: harness, Path: path, Digest: digest})
		binding.own(owned, harness, path, "")

		if name != "greeter" {
			continue
		}

		installer, err := os.ReadFile(filepath.Join(config, "config.yaml")) //nolint:gosec // G304: test home.
		if err != nil || !strings.Contains(string(installer), "args:") ||
			!strings.Contains(string(installer), "globalArgs:") {
			return errors.New("invalid agnthub configuration: skillInstaller.args is required")
		}

		if fakeEnv("FAKE_AGNTHUB_RUNS_INSTALLER") == "1" {
			source := fakeSkillDep(ref) + "#" + skillCommit
			if fakeEnv("FAKE_AGNTHUB_RESOLVES_SHORTHAND") == "1" {
				source = "acme/skills#" + skillCommit
			}

			command, err := fakeInstallerCommand(config, source, "fixture-greeter", "universal")
			if err != nil {
				return err
			}

			//nolint:gosec // G204: the test's configured skill installer, as agnthub runs it.
			installer := exec.CommandContext(context.Background(), command[0], command[1:]...)
			if output, err := installer.CombinedOutput(); err != nil {
				return fmt.Errorf("skill installer: %w: %s", err, output)
			}
		}

		skill := filepath.Join(home, ".agents", "skills", "fixture-greeter")
		if harness == "claude" {
			skill = filepath.Join(home, ".claude", "skills", "fixture-greeter")
		}

		// As agnthub, it never replaces a copy that is there, and owns only its own.
		mode := "installed"

		if !registry.Exists(skill) {
			body := "fixture-greeter" + fakeEnv("FAKE_DEPENDENCY_VERSION") + "\n"
			if err = writeFakeFile(filepath.Join(skill, "SKILL.md"), body); err != nil {
				return err
			}
		} else if !slices.ContainsFunc(lock.Skills, func(s registry.LockedSkill) bool { return s.Path == skill }) {
			mode = "reused"
		}

		// As agnthub, one entry per skill directory, with the harnesses
		// that use it, and a record of each binding it installed it for.
		locked := registry.LockedSkill{
			Source: registry.LockedSource{
				Kind: "git", Locator: strings.TrimPrefix(fakeSkillDep(ref), "https://"), Revision: skillCommit,
			},
			Skill: "fixture-greeter", Path: skill, Mode: mode, Harnesses: []string{harness},
		}

		if i := slices.IndexFunc(lock.Skills, func(s registry.LockedSkill) bool {
			return s.Skill == locked.Skill && s.Path == skill
		}); i >= 0 {
			locked.Harnesses = lock.Skills[i].Harnesses
			if !slices.Contains(locked.Harnesses, harness) {
				locked.Harnesses = append(locked.Harnesses, harness)
			}

			lock.Skills[i] = locked
		} else {
			lock.Skills = append(lock.Skills, locked)
		}

		binding.own(owned, harness, skill, locked.Skill)
	}

	lock.Agents = append(lock.Agents, agent)

	if fakeEnv("FAKE_AGNTHUB_FOREIGN") == "1" {
		lock.Agents = append(lock.Agents, registry.LockedAgent{
			Source: registry.LockedSource{Kind: "local", Locator: "/tmp/agents"}, Agent: "helper",
			Origin: "dependency",
		})
	}

	if fakeEnv("FAKE_AGNTHUB_FAILS") == "1" {
		if err := writeFakeJSON(filepath.Join(config, "global-lock.json"), lock); err != nil {
			return err
		}

		if err := writeFakeJSON(fakeOwnershipPath(home), owned); err != nil {
			return err
		}

		return errors.New("failed after writing")
	}

	return nil
}

// fakeSkillDep is greeter's skill dependency: at the Registry's git origin
// of ref (FAKE_AGNTHUB_DEP_REPO, else acme/skills), or as a GitHub shorthand with
// FAKE_AGNTHUB_SHORTHAND_DEP.
func fakeSkillDep(ref string) string {
	if fakeEnv("FAKE_AGNTHUB_SHORTHAND_DEP") == "1" {
		return "acme/skills"
	}

	origin, _, _ := strings.Cut(ref, "/github.com/")

	return origin + "/github.com/" + cmp.Or(fakeEnv("FAKE_AGNTHUB_DEP_REPO"), "acme/skills") + ".git"
}

type fakeSkillLock struct {
	Skills  map[string]map[string]string `json:"skills"`
	Version int                          `json:"version"`
}

// fakeReceipts copies hep's receipts (install.json) to the file
// FAKE_RECEIPTS names, if any: what they are as a tool runs.
func fakeReceipts() error {
	path := fakeEnv("FAKE_RECEIPTS")
	if path == "" {
		return nil
	}

	body, err := os.ReadFile(filepath.Join(fakeEnv("XDG_CONFIG_HOME"), "hep", "gateway", "install.json"))
	if err != nil {
		return err
	}

	return os.WriteFile(path, body, 0o600) //nolint:gosec // G703: a file the test names in its own home.
}

// fakeOwnSkills is the directory the skills CLI 1.9.0 takes for agent's own,
// "" for one that reads the shared copy.
func fakeOwnSkills(home, agent string) string {
	dir := ""

	switch agent {
	case "claude-code":
		dir = fakeEnv("CLAUDE_CONFIG_DIR")
		if dir == "" {
			dir = filepath.Join(home, ".claude")
		}
	case "hermes-agent":
		dir = fakeEnv("HERMES_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".hermes")
		}
	case "openclaw":
		dir = filepath.Join(home, ".openclaw")

		for _, name := range []string{".openclaw", ".clawdbot", ".moltbot"} {
			if registry.Exists(filepath.Join(home, name)) {
				return filepath.Join(home, name)
			}
		}
	}

	return dir
}

// fakeLink links link to the shared copy canonical as the skills CLI does: over
// what is there, unless that is the copy itself, through a linked directory.
// FAKE_SKILLS_KEEPS_COPIES leaves a copy there.
func fakeLink(canonical, link string) error {
	if registry.Exists(link) && registry.Aliases(link, canonical) {
		return nil
	}

	if fakeEnv("FAKE_SKILLS_KEEPS_COPIES") == "1" && registry.Exists(link) {
		return nil
	}

	if err := os.RemoveAll(link); err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		return err
	}

	return os.Symlink(canonical, link)
}

// fakeSkills adds a skill as the skills CLI does: one copy in
// ~/.agents/skills, linked (with --copy: copied) into the skills of the
// harnesses with a directory of their own, and its lock entry. It starts with fakeReceipts;
// FAKE_SKILLS_FAILS makes it fail before anything else,
// FAKE_SKILLS_INTERRUPTED stop before the lock entry ("partial": with the
// skill half written).
func fakeSkills(home string, args []string) error {
	if args[0] != "add" {
		return fmt.Errorf("hep ran skills %s", args[0])
	}

	if err := fakeReceipts(); err != nil {
		return err
	}

	if fakeEnv("FAKE_SKILLS_FAILS") == "1" {
		return errors.New("failed")
	}

	lockPath := filepath.Join(home, ".agents", ".skill-lock.json")

	lock := fakeSkillLock{Version: 3, Skills: map[string]map[string]string{}}
	if err := readFakeJSON(lockPath, &lock); err != nil {
		return err
	}

	ref, commit, _ := strings.Cut(args[1], "#")
	name := flagValues(args, "--skill")[0]
	canonical := filepath.Join(home, ".agents", "skills", name)
	agents := flagValues(args, "--agent")
	body := name + " at " + commit + "\n"

	if fakeEnv("FAKE_SKILLS_INTERRUPTED") == "partial" {
		body = name
	}

	var own []string

	for _, agent := range agents {
		if dir := fakeOwnSkills(home, agent); dir != "" {
			own = append(own, filepath.Join(dir, "skills", name))
		}
	}

	// For one of those alone skills 1.9 copies straight into its directory,
	// and with --copy it makes the shared copy only for another agent.
	copies := slices.Contains(args, "--copy")
	if len(agents) > 1 && (!copies || len(own) < len(agents)) || len(own) == 0 {
		if err := writeFakeFile(filepath.Join(canonical, "SKILL.md"), body); err != nil {
			return err
		}
	} else {
		copies = true
	}

	for _, link := range own {
		if copies {
			if info, err := os.Lstat(link); err == nil && info.Mode()&os.ModeSymlink != 0 {
				if err = os.Remove(link); err != nil {
					return err
				}
			}

			if err := writeFakeFile(filepath.Join(link, "SKILL.md"), body); err != nil {
				return err
			}

			continue
		}

		if err := fakeLink(canonical, link); err != nil {
			return err
		}
	}

	if fakeEnv("FAKE_SKILLS_INTERRUPTED") != "" {
		return errors.New("interrupted")
	}

	lock.Skills[name] = map[string]string{"source": ref, "sourceUrl": ref, "sourceType": "git", "commit": commit}

	return writeFakeJSON(lockPath, lock)
}
