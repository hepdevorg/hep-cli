package cli_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/registry"
)

// fakeToolEnv makes the test binary act as the fake agnthub or skills CLI
// the fixture's pinned tools run: they keep the tools' locks and place
// files as the real ones do, so hep's verification has something to check.
const fakeToolEnv = "HEP_FAKE_TOOL"

func TestMain(m *testing.M) {
	//nolint:forbidigo // the test binary's own re-exec switch, read before any test runs.
	if tool := os.Getenv(fakeToolEnv); tool != "" {
		os.Exit(runFakeTool(tool, os.Args[1:]))
	}

	os.Exit(m.Run())
}

// fakeEnv is the fake tool's environment.
func fakeEnv(name string) string {
	return os.Getenv(name) //nolint:forbidigo // the fake tool's own environment, as a real tool reads it.
}

func runFakeTool(tool string, args []string) int {
	home := fakeEnv("HOME")
	logLine(filepath.Join(home, "tools.log"), tool+" "+strings.Join(args, " "))

	var gitConfig []string

	for i := range 8 {
		if key := fakeEnv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i)); key != "" {
			gitConfig = append(gitConfig, key+"="+fakeEnv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)))
		}
	}

	logLine(filepath.Join(home, "tools.env"), strings.Join(append([]string{
		"count=" + fakeEnv("GIT_CONFIG_COUNT"), "prompt=" + fakeEnv("GIT_TERMINAL_PROMPT"),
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

type fakeAgnthubLock struct {
	Agents  []registry.LockedAgent `json:"agents"`
	Skills  []registry.LockedSkill `json:"skills"`
	Version int                    `json:"version"`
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

// fakeAgnthub installs an agent's file per harness and, for greeter, its
// skill fixture-greeter (as agnthub does through the skill installer, which
// needs a complete skillInstaller); it removes agents by key and cleans up
// dependencies nothing requires.
func fakeAgnthub(home string, args []string) error {
	config := filepath.Join(fakeEnv("XDG_CONFIG_HOME"), "agnthub")
	lockPath := filepath.Join(config, "global-lock.json")

	lock := fakeAgnthubLock{Version: 1}
	if err := readFakeJSON(lockPath, &lock); err != nil {
		return err
	}

	artifact := func(harness, name string) string {
		return map[string]string{
			"claude": filepath.Join(home, ".claude", "agents", name+".md"),
			"omp":    filepath.Join(home, ".omp", "agent", "agents", name+".md"),
			"codex":  filepath.Join(home, ".codex", "agents", name+".toml"),
		}[harness]
	}

	switch {
	case args[0] == "add":
		ref, commit, _ := strings.Cut(args[1], "#")
		name := flagValues(args, "--agent")[0]

		if fakeEnv("FAKE_AGNTHUB_PLACES_NOTHING") == "1" {
			return nil
		}

		agent := registry.LockedAgent{
			Source: registry.LockedSource{Kind: "git", Locator: strings.TrimPrefix(ref, "https://"), Revision: commit},
			Agent:  name, Origin: "direct",
		}

		lock.Agents = slices.DeleteFunc(
			lock.Agents,
			func(a registry.LockedAgent) bool { return a.Key() == agent.Key() },
		)

		for _, harness := range flagValues(args, "--harness") {
			path := artifact(harness, name)
			if err := writeFakeFile(path, "agent "+name+"\n"); err != nil {
				return err
			}

			agent.Artifacts = append(agent.Artifacts, registry.LockedArtifact{Harness: harness, Path: path})

			if name != "greeter" {
				continue
			}

			installer, err := os.ReadFile(filepath.Join(config, "config.yaml")) //nolint:gosec // G304: test home.
			if err != nil || !strings.Contains(string(installer), "args:") ||
				!strings.Contains(string(installer), "globalArgs:") {
				return errors.New("invalid agnthub configuration: skillInstaller.args is required")
			}

			skill := filepath.Join(home, ".agents", "skills", "fixture-greeter")
			if harness == "claude" {
				skill = filepath.Join(home, ".claude", "skills", "fixture-greeter")
			}

			if err = writeFakeFile(filepath.Join(skill, "SKILL.md"), "fixture-greeter\n"); err != nil {
				return err
			}

			lock.Skills = append(lock.Skills, registry.LockedSkill{
				Source: registry.LockedSource{Kind: "github", Locator: "acme/skills", Revision: skillCommit},
				Skill:  "fixture-greeter", Path: skill, Mode: "installed",
			})
		}

		lock.Agents = append(lock.Agents, agent)
	case args[1] == "--clean-dependencies":
		names := flagValues(args, "--clean-dependencies")
		required := slices.ContainsFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Agent == "greeter" })

		lock.Skills = slices.DeleteFunc(lock.Skills, func(s registry.LockedSkill) bool {
			if !slices.Contains(names, s.Skill) || required {
				return false
			}

			return os.RemoveAll(s.Path) == nil
		})
	default:
		i := slices.IndexFunc(lock.Agents, func(a registry.LockedAgent) bool { return a.Key() == args[1] })
		if i < 0 {
			return fmt.Errorf("agent %q is not installed", args[1])
		}

		harnesses := flagValues(args, "--harness")
		lock.Agents[i].Artifacts = slices.DeleteFunc(lock.Agents[i].Artifacts, func(a registry.LockedArtifact) bool {
			return slices.Contains(harnesses, a.Harness) && os.Remove(a.Path) == nil
		})

		if len(lock.Agents[i].Artifacts) == 0 {
			lock.Agents = slices.Delete(lock.Agents, i, i+1)
		}
	}

	return writeFakeJSON(lockPath, lock)
}

type fakeSkillLock struct {
	Skills  map[string]map[string]string `json:"skills"`
	Version int                          `json:"version"`
}

// fakeSkills keeps one copy of each skill in ~/.agents/skills, linked into
// Claude Code's skills; it removes that copy only once no agent it detects
// outside the removal could read it (~/.codex, ~/.pi/agent,
// ~/.config/opencode), as skills 1.9.0 does.
func fakeSkills(home string, args []string) error {
	lockPath := filepath.Join(home, ".agents", ".skill-lock.json")

	lock := fakeSkillLock{Version: 3, Skills: map[string]map[string]string{}}
	if err := readFakeJSON(lockPath, &lock); err != nil {
		return err
	}

	canonical := func(name string) string { return filepath.Join(home, ".agents", "skills", name) }
	link := func(name string) string { return filepath.Join(home, ".claude", "skills", name) }
	detected := map[string]string{
		"codex": filepath.Join(home, ".codex"), "pi": filepath.Join(home, ".pi", "agent"),
		"opencode": filepath.Join(home, ".config", "opencode"),
	}
	displays := map[string]string{"codex": "Codex", "pi": "Pi", "opencode": "OpenCode"}

	switch args[0] {
	case "add":
		ref, commit, _ := strings.Cut(args[1], "#")
		name := flagValues(args, "--skill")[0]

		if err := writeFakeFile(filepath.Join(canonical(name), "SKILL.md"), name+"\n"); err != nil {
			return err
		}

		if slices.Contains(flagValues(args, "--agent"), "claude-code") {
			if err := os.MkdirAll(filepath.Dir(link(name)), 0o700); err != nil {
				return err
			}

			if err := os.Symlink(canonical(name), link(name)); err != nil && !os.IsExist(err) {
				return err
			}
		}

		lock.Skills[name] = map[string]string{"source": ref, "sourceUrl": ref, "commit": commit}
	case "remove":
		name, targets := args[1], flagValues(args, "--agent")
		if slices.Contains(targets, "claude-code") {
			if err := os.Remove(link(name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}

		used := registry.Exists(link(name))
		for agent, dir := range detected {
			used = used || registry.Exists(dir) && !slices.Contains(targets, agent)
		}

		if !used {
			if err := os.RemoveAll(canonical(name)); err != nil {
				return err
			}

			delete(lock.Skills, name)
		}
	case "list":
		var listed []map[string]any

		for name := range lock.Skills {
			if !registry.Exists(canonical(name)) {
				continue
			}

			agents := []string{}
			if registry.Exists(link(name)) {
				agents = append(agents, "Claude Code")
			}

			for agent, dir := range detected {
				if registry.Exists(dir) {
					agents = append(agents, displays[agent])
				}
			}

			listed = append(listed, map[string]any{"name": name, "agents": agents})
		}

		body, err := sonic.Marshal(listed)
		if err != nil {
			return err
		}

		_, err = os.Stdout.Write(body) //nolint:forbidigo // the fake tool's own stdout.

		return err
	}

	return writeFakeJSON(lockPath, lock)
}
