package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// OwnSkills is a harness the skills CLI gives skills in a directory of the
// harness's own, besides or instead of the shared ~/.agents/skills.
type OwnSkills struct {
	// home is the harness's directory that holds its skills directory.
	home    func(source config.Source) (string, error)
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
	{Harness: "hermes", Variable: "HERMES_HOME", home: hermesHome, Copies: true},
	{Harness: "openclaw", home: openClawHome, Copies: true},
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

// openClawReadsSkills: the skills CLI installs into openClawHome whatever
// state directory OpenClaw uses, which each of these moves (the
// configuration file's directory becomes it).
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
				"OpenClaw does not read "+filepath.Join(dir, "skills")+", where hep installs "+
					"skills, while "+setting.name+" is set; unset it to install skills for OpenClaw's usual profile",
			)
		}
	}

	return nil
}
