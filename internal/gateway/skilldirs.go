package gateway

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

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
	default:
		return nil
	}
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
	root, err := dirVar(source, "HERMES_HOME")
	if err != nil {
		return err
	}

	switch {
	case root == "":
		home, err := source.Home()
		if err != nil {
			return err
		}

		root = filepath.Join(home, ".hermes")
	case filepath.Base(filepath.Dir(root)) == "profiles":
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

// openClawReadsSkills: the skills CLI installs into ~/.openclaw/skills
// whatever state directory OpenClaw uses, which each of these moves (the
// configuration file's directory becomes it).
func openClawReadsSkills(source config.Source) error {
	home, err := source.Home()
	if err != nil {
		return err
	}

	for name, usual := range map[string]string{
		"OPENCLAW_STATE_DIR":   filepath.Join(home, ".openclaw"),
		"OPENCLAW_CONFIG_PATH": filepath.Join(home, ".openclaw", "openclaw.json"),
		"OPENCLAW_HOME":        home,
		"OPENCLAW_PROFILE":     "default",
	} {
		if value := strings.TrimSpace(source.Get(name)); value != "" && filepath.Clean(value) != usual {
			return exit.New(
				exit.Blocked,
				"OpenClaw does not read ~/.openclaw/skills, where hep installs skills, while "+
					name+" is set; unset it to install skills for OpenClaw's usual profile",
			)
		}
	}

	return nil
}
