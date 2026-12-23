package cli_test

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/cli"
)

// TestCommandReference holds docs/commands.md to the command tree: every
// command is written in full (`hep <path>`), and every flag of a command is
// named in a section that writes that command.
func TestCommandReference(t *testing.T) {
	body, err := os.ReadFile("../../docs/commands.md")
	if err != nil {
		t.Fatal(err)
	}

	sections := referenceSections(string(body))

	var check func(command *cobra.Command)

	check = func(command *cobra.Command) {
		children := 0

		for _, child := range command.Commands() {
			if !child.Hidden && child.Name() != "help" {
				children++

				check(child)
			}
		}

		if !command.HasParent() {
			return
		}

		path := command.CommandPath()
		written := regexp.MustCompile(regexp.QuoteMeta(path) + `(?:[^\w-]|$)`)
		mine := slices.DeleteFunc(slices.Clone(sections), func(section string) bool {
			return !written.MatchString(section)
		})

		if len(mine) == 0 {
			// A group is covered by its subcommands.
			if children == 0 {
				t.Errorf("docs/commands.md never writes `%s`", path)
			}

			return
		}

		command.LocalFlags().VisitAll(func(flag *pflag.Flag) {
			switch flag.Name {
			case "help", "json", "qa", "env", "version":
				return
			}

			named := regexp.MustCompile("--" + regexp.QuoteMeta(flag.Name) + `(?:[^\w-]|$)`)
			if !flag.Hidden && !slices.ContainsFunc(mine, named.MatchString) {
				t.Errorf("docs/commands.md: no section on `%s` names --%s", path, flag.Name)
			}
		})
	}

	check(cli.New(&cli.Env{}))
}

// environmentFlags are written between the words of a command, as in
// `hep --qa brain ls`.
var environmentFlags = regexp.MustCompile(` --(?:qa|env (?:qa\\?\|prod|qa|prod|<env>))`)

// referenceSections splits the reference at its headings, outside code fences,
// and drops the environment flags.
func referenceSections(body string) []string {
	var (
		sections []string
		section  strings.Builder
		fenced   bool
	)

	for line := range strings.Lines(body) {
		if strings.HasPrefix(line, "```") {
			fenced = !fenced
		}

		if !fenced && strings.HasPrefix(line, "##") {
			sections = append(sections, section.String())
			section.Reset()
		}

		section.WriteString(environmentFlags.ReplaceAllString(line, ""))
	}

	return append(sections, section.String())
}
