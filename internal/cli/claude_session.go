package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

func claudeCommand(env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "claude [--direct] [--] [claude arguments]",
		Short: "Start Claude Code; --direct runs the session on your own Anthropic login",
		Long: "Start Claude Code with the arguments that follow. With --direct the session uses your own " +
			"claude.ai login and Anthropic's models instead of hepos Gateway: hep passes Claude Code its " +
			"direct-session settings (hep-direct.settings.json next to Claude Code's user settings) with " +
			"--settings, refreshing them first. --direct needs hepos Gateway installed in Claude Code's user " +
			"settings (`hep install gateway --harness claude-code`). hep's --json and --qa are refused (exit " +
			"2), before or after `claude`. Every other argument, --help included, goes to Claude Code; put " +
			"`--` before arguments hep would read.",
		Args:               cobra.ArbitraryArgs,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			direct, args, err := claudeArgs(args)
			if err != nil {
				return err
			}

			path, found := gateway.LookPath(env.Source, "claude")
			if !found {
				return exit.New(exit.NotFound, "Claude Code (claude) is not on PATH")
			}

			argv := make([]string, 0, len(args)+3)
			argv = append(argv, "claude")

			if direct {
				settings, err := claudeDirectSettings(cmd, env)
				if err != nil {
					return err
				}

				argv = append(argv, "--settings", settings)
			}

			// An interrupt during the refresh must not start Claude Code.
			if err = cmd.Context().Err(); err != nil {
				return err
			}

			if err = env.Exec(path, append(argv, args...)); err != nil {
				return fmt.Errorf("start Claude Code (%s): %w", path, err)
			}

			return nil
		},
	}
}

// claudeArgs splits hep's own leading arguments (--direct, then an optional
// `--`) from Claude Code's. hep's root flags arrive here too, from either
// side of `claude` (cobra parses no flags of this command); they mean
// nothing to a session, so they are refused rather than handed to claude.
func claudeArgs(args []string) (direct bool, rest []string, err error) {
	for i, arg := range args {
		switch name, _, _ := strings.Cut(arg, "="); name {
		case "--direct":
			direct = true
		case "--json", "--qa":
			return false, nil, exit.New(exit.Usage, "hep claude takes no "+name+"; put `--` before arguments "+
				"meant for Claude Code")
		case "--":
			return direct, args[i+1:], nil
		default:
			return direct, args[i:], nil
		}
	}

	return direct, nil, nil
}

// claudeDirectSettings brings the direct-session settings of the hepos
// Gateway install in Claude Code's user settings up to date, and returns
// their file.
func claudeDirectSettings(cmd *cobra.Command, env *Env) (string, error) {
	home, err := env.Source.Home()
	if err != nil {
		return "", err
	}

	settings, err := gateway.ClaudeUserSettings(env.Source, home)
	if err != nil {
		return "", err
	}

	self, err := env.Executable()
	if err != nil {
		return "", err
	}

	cwd, err := env.Getwd()
	if err != nil {
		return "", err
	}

	service, err := newHepService(env, cmd, self, cwd)
	if err != nil {
		return "", err
	}

	install, err := service.ClaudeUserInstall(settings)
	if err != nil {
		return "", err
	}

	if install == nil {
		return "", exit.New(exit.NotFound, "no user-scope hepos Gateway install of Claude Code was found for "+
			settings+"; --direct overrides that install's settings (`hep install gateway --harness claude-code`)")
	}

	profile, err := lookupProfile(env, cmd, install.Env)
	if err != nil {
		return "", err
	}

	unlock, err := service.Lock()
	if err != nil {
		return "", err
	}
	defer unlock()

	harness, _ := gateway.LookupHarness(claudeCode)
	version, _ := gateway.ParseVersion(install.HarnessVersion)
	file := gateway.ClaudeDirectFile(settings)
	_, statErr := os.Lstat(file)

	// The file is hep's alone: a missing one is recreated, an edited one
	// left to the person.
	plan, err := service.PlanInstall(cmd.Context(), gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: profile, Auth: install.Auth, Scope: install.Scope,
		Harnesses: []gateway.Detected{{Harness: harness, Version: version, Found: true, Known: true}},
		Only:      gateway.ClaudeDirectValue, Force: errors.Is(statErr, fs.ErrNotExist),
	})
	switch {
	case exit.CodeOf(err) == exit.Conflict:
		return "", exit.New(exit.Conflict, file+" changed since hep wrote it; restore it with `hep install "+
			"gateway --harness claude-code --env "+install.Env+" --force`")
	case err != nil:
		return "", err
	case !plan.Changed():
		return file, nil
	}

	if err = service.Apply(plan); err != nil {
		return "", err
	}

	env.noteOnce("hep: wrote Claude Code's direct-session settings to " + file)

	return file, nil
}
