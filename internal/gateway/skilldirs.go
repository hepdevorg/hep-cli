package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// OwnSkills is a harness the skills CLI gives skills in a directory of the
// harness's own, besides or instead of the shared ~/.agents/skills.
type OwnSkills struct {
	// home is the harness's directory that holds its skills directory.
	home func(source config.Source) (string, error)
	// shared reports whether the harness reads ~/.agents/skills too; nil when
	// it never does. A copy in its own directory would then be a second one.
	shared  func(source config.Source) bool
	Harness string
	// Variable is the environment variable that selects the directory; empty
	// when none does.
	Variable string
	// Copies: the harness warns about or refuses links out of its directory,
	// so it gets a copy of the shared copy, never a link.
	Copies bool
}

// ownSkills is every such harness.
var ownSkills = []OwnSkills{
	{Harness: "claude-code", Variable: "CLAUDE_CONFIG_DIR", home: claudeHome},
	{Harness: "hermes", Variable: "HERMES_HOME", home: hermesHome, shared: hermesReadsShared, Copies: true},
	{Harness: "openclaw", home: openClawHome, shared: func(config.Source) bool { return true }, Copies: true},
}

// Dir is the skills directory source selects: where the skills CLI (1.9.0)
// places the harness's skills.
func (o OwnSkills) Dir(source config.Source) (string, error) {
	home, err := o.home(source)
	if err != nil {
		return "", err
	}

	return filepath.Join(home, "skills"), nil
}

// ReadsShared reports whether the harness, as source configures it, reads the
// shared ~/.agents/skills besides its own directory.
func (o OwnSkills) ReadsShared(source config.Source) bool { return o.shared != nil && o.shared(source) }

// SharedSkills is the directory of the one copy several harnesses read.
func SharedSkills(source config.Source) (string, error) {
	home, err := source.Home()

	return filepath.Join(home, ".agents", "skills"), err
}

// UserSkillDirs are the directories besides SharedSkills harness id (in omp's
// profile) reads user skills from. One hep cannot tell is left out.
func UserSkillDirs(source config.Source, id, profile string) []string {
	home, err := source.Home()
	if err != nil {
		return nil
	}

	in := PlanInput{Source: source, Home: home, HarnessProfile: profile}
	claude := func() (string, error) { return claudeConfigDir(source, home) }
	codex := func() (string, error) {
		dir, err := dirVar(source, "CODEX_HOME")
		if err != nil || dir != "" {
			return dir, err
		}

		return filepath.Join(home, ".codex"), nil
	}

	under := func(dir ...string) func() (string, error) {
		return func() (string, error) { return filepath.Join(append([]string{home}, dir...)...), nil }
	}

	homes := map[string][]func() (string, error){
		"omp":         {func() (string, error) { return ompAgentDir(in) }},
		"claude-code": {claude},
		"codex":       {codex},
		"opencode":    {func() (string, error) { return openCodeConfigDir(in) }, claude},
		"pi":          {func() (string, error) { return piAgentDir(in) }},
		"copilot":     {func() (string, error) { return copilotDir(source, home) }},
		"grok":        {func() (string, error) { return grokHome(source, home) }, claude, under(".cursor")},
		"cursor":      {under(".cursor"), claude, codex},
		"hermes":      {func() (string, error) { return hermesHome(source) }},
		"openclaw":    {func() (string, error) { return openClawHome(source) }},
		"kiro": {func() (string, error) {
			dir, err := dirVar(source, "KIRO_HOME")
			if err != nil || dir != "" {
				return dir, err
			}

			return filepath.Join(home, ".kiro"), nil
		}},
		"antigravity": {under(".gemini", "config"), under(".gemini"), under(".gemini", "antigravity-cli")},
	}[id]

	dirs := make([]string, 0, len(homes))

	for _, find := range homes {
		if dir, err := find(); err == nil {
			dirs = append(dirs, filepath.Join(dir, "skills"))
		}
	}

	return dirs
}

// ProjectSkillDirs are the directories coding tools started in cwd read a
// project's skills from: those of each directory up to the Git worktree's root.
func ProjectSkillDirs(cwd string) []string {
	var dirs []string

	for root, dir := worktreeRoot(cwd), cwd; ; dir = filepath.Dir(dir) {
		dirs = append(dirs, filepath.Join(dir, ".agents", "skills"), filepath.Join(dir, ".claude", "skills"))

		if dir == root {
			return dirs
		}
	}
}

// OwnSkillHarnesses lists the harnesses with a skills directory of their own.
func OwnSkillHarnesses() []OwnSkills { return slices.Clone(ownSkills) }

// LookupOwnSkills finds harness id's own skills directory; it is false for a
// harness that reads the shared copy.
func LookupOwnSkills(id string) (OwnSkills, bool) {
	i := slices.IndexFunc(ownSkills, func(o OwnSkills) bool { return o.Harness == id })
	if i < 0 {
		return OwnSkills{}, false
	}

	return ownSkills[i], true
}

func claudeHome(source config.Source) (string, error) {
	home, err := source.Home()
	if err != nil {
		return "", err
	}

	return claudeConfigDir(source, home)
}

// hermesHome is $HERMES_HOME, else ~/.hermes.
func hermesHome(source config.Source) (string, error) {
	dir, err := dirVar(source, "HERMES_HOME")
	if err != nil || dir != "" {
		return dir, err
	}

	home, err := source.Home()

	return filepath.Join(home, ".hermes"), err
}

// hermesReadsShared: Hermes reads the directories its configuration adds
// (skills.external_dirs). One hep cannot read counts as adding none.
func hermesReadsShared(source config.Source) bool {
	root, err := hermesHome(source)
	if err != nil {
		return false
	}

	shared, err := SharedSkills(source)
	if err != nil {
		return false
	}

	body, _, _, err := readFile(filepath.Join(root, "config.yaml"))
	if err != nil {
		return false
	}

	var file struct {
		Skills struct {
			// A path, or a list of them.
			External yaml.Node `yaml:"external_dirs"`
		} `yaml:"skills"`
	}

	if yaml.Unmarshal(body, &file) != nil {
		return false
	}

	for _, node := range append([]*yaml.Node{&file.Skills.External}, file.Skills.External.Content...) {
		if node.Kind != yaml.ScalarNode {
			continue
		}

		dir := os.Expand(node.Value, source.Get)
		if rest, ok := strings.CutPrefix(dir, "~/"); ok {
			dir = filepath.Join(filepath.Dir(filepath.Dir(shared)), rest)
		}

		if filepath.Clean(dir) == shared {
			return true
		}
	}

	return false
}

// openClawHome is ~/.openclaw, or the directory of an earlier name OpenClaw
// had while only that one exists.
func openClawHome(source config.Source) (string, error) {
	home, err := source.Home()
	if err != nil {
		return "", err
	}

	for _, name := range []string{".openclaw", ".clawdbot", ".moltbot"} {
		if _, err := os.Lstat(filepath.Join(home, name)); err == nil {
			return filepath.Join(home, name), nil
		}
	}

	return filepath.Join(home, ".openclaw"), nil
}

// ReadsInstalledSkills checks that harness id reads the user skills
// directory the skills CLI installs into. Some harnesses move theirs with
// settings the skills CLI does not follow.
func ReadsInstalledSkills(source config.Source, id string) error {
	switch id {
	case "copilot":
		return copilotReadsSkills(source)
	case "hermes":
		return hermesReadsSkills(source)
	case "openclaw":
		return openClawReadsSkills(source)
	}

	if own, ok := LookupOwnSkills(id); ok {
		_, err := own.Dir(source)

		return err
	}

	return nil
}

// copilotReadsSkills: Copilot CLI reads ~/.agents/skills, but not with a
// COPILOT_HOME of its own.
func copilotReadsSkills(source config.Source) error {
	home, err := source.Home()
	if err != nil {
		return err
	}

	dir, err := copilotDir(source, home)
	if err != nil || dir == filepath.Join(home, ".copilot") {
		return err
	}

	return exit.New(exit.Blocked, "GitHub Copilot CLI does not read ~/.agents/skills, where hep installs skills, "+
		"while COPILOT_HOME is set; unset it to install skills for Copilot CLI")
}

// hermesReadsSkills: a bare `hermes` follows the profile saved in its root's
// active_profile unless HERMES_HOME names a profile's own directory. The
// skills CLI knows only HERMES_HOME.
func hermesReadsSkills(source config.Source) error {
	root, err := hermesHome(source)
	if err != nil {
		return err
	}

	if source.Get("HERMES_HOME") != "" && filepath.Base(filepath.Dir(root)) == "profiles" {
		return nil
	}

	body, _, _, err := readFile(filepath.Join(root, "active_profile"))
	if err != nil {
		return exit.New(exit.Blocked, "could not read which Hermes profile is active: "+err.Error())
	}

	profile := strings.TrimSpace(strings.TrimPrefix(string(body), "\ufeff"))
	if profile == "" || profile == "default" {
		return nil
	}

	return exit.New(exit.Blocked, fmt.Sprintf("Hermes uses the profile %q, not the skills in %s; set HERMES_HOME to "+
		"that profile's directory (under %s) to install skills there", profile, root, filepath.Join(root, "profiles")))
}

// openClawReadsSkills: OpenClaw reads ~/.agents/skills only with its usual
// state directory, which each of these moves (the configuration file's
// directory becomes it).
func openClawReadsSkills(source config.Source) error {
	home, err := source.Home()
	if err != nil {
		return err
	}

	dir, err := openClawHome(source)
	if err != nil {
		return err
	}

	value := func(name string) string {
		if set := strings.TrimSpace(source.Get(name)); set != "" {
			return filepath.Clean(set)
		}

		return ""
	}

	configDir := value("OPENCLAW_CONFIG_PATH")
	if configDir != "" {
		configDir = filepath.Dir(configDir)
	}

	for _, setting := range []struct{ name, value, usual string }{
		{"OPENCLAW_STATE_DIR", value("OPENCLAW_STATE_DIR"), dir},
		{"OPENCLAW_CONFIG_PATH", configDir, dir},
		{"OPENCLAW_HOME", value("OPENCLAW_HOME"), home},
		{"OPENCLAW_PROFILE", value("OPENCLAW_PROFILE"), "default"},
	} {
		if setting.value != "" && setting.value != setting.usual {
			return exit.New(
				exit.Blocked,
				"OpenClaw does not read ~/.agents/skills, where hep installs skills, while "+setting.name+
					" is set; unset it to install skills for OpenClaw's usual profile",
			)
		}
	}

	return nil
}
