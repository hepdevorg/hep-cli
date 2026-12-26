package cli_test

import (
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// consoleCommands are commands that hepos's web consoles tell people to paste:
// hepos Gateway's "Use it" step, and hepos Registry's setup and skill pages. A
// console is released apart from hep, so before a change here, change the console.
var consoleCommands = []string{
	"hep install --harness claude-code",
	"hep install --harness codex",
	"hep install --harness omp",
	"hep install --harness opencode",
	"hep install --harness pi",
	"hep gateway refresh --harness claude-code",
	"hep skills add anthropics/skills --skill pdf --agent claude-code",
	"hep subagent add disler/claude-code-hooks-mastery --agent llm-ai-agents-and-eng-research --harness claude-code",
}

// TestConsoleCommandsAreAccepted: hep takes what the consoles show, in production
// and on QA. A renamed command or a removed flag exits with a usage error, as
// `hep install gateway` did while the Gateway console still showed it.
func TestConsoleCommandsAreAccepted(t *testing.T) {
	t.Parallel()

	for _, environment := range []string{"", " --qa"} {
		f := newFixture(t)
		f.useDefaultEnvironment = true
		f.terminal = true
		f.mustRun("", strings.Fields("login"+environment)...)

		for _, command := range consoleCommands {
			args := strings.Fields(strings.TrimPrefix(command, "hep ") + environment)

			_, stderr, code := f.run("y\n", args...)
			if code == int(exit.Usage) || code != 0 && (args[0] == "install" || args[0] == "gateway") {
				t.Errorf("%s%s = %d, %q", command, environment, code, stderr)
			}
		}
	}
}
