package cli_test

import (
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hepdevorg/hep-cli/internal/cli"
)

// TestCommandReference holds the command reference (docs/commands.md and its
// pages in docs/commands/) to the command tree: every command is written in
// full (`hep <path>`), and every flag of a command is named in a section that
// writes that command.
func TestCommandReference(t *testing.T) {
	sections := commandReference(t)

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
				t.Errorf("the command reference never writes `%s`", path)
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
				t.Errorf("the command reference: no section on `%s` names --%s", path, flag.Name)
			}
		})
	}

	check(cli.New(&cli.Env{}))
}

// commandReference reads the index and every page, as sections.
func commandReference(t *testing.T) []string {
	t.Helper()

	docs := os.DirFS("../../docs")

	pages, err := fs.Glob(docs, "commands/*.md")
	if err != nil {
		t.Fatal(err)
	}

	var sections []string

	for _, page := range append(pages, "commands.md") {
		body, err := fs.ReadFile(docs, page)
		if err != nil {
			t.Fatal(err)
		}

		sections = append(sections, referenceSections(string(body))...)
	}

	return sections
}

// environmentFlags are written between the words of a command, as in
// `hep --qa brain ls`.
var environmentFlags = regexp.MustCompile(` --(?:qa|env (?:qa\\?\|prod|qa|prod|<env>))`)

// referenceSections splits the reference at its headings and command table
// rows, outside code fences, and drops the environment flags. A row is its own
// section so that one command's flag does not count for its neighbours.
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

		if !fenced && (strings.HasPrefix(line, "##") || strings.HasPrefix(line, "| `hep ")) {
			sections = append(sections, section.String())
			section.Reset()
		}

		section.WriteString(environmentFlags.ReplaceAllString(line, ""))
	}

	return append(sections, section.String())
}

// TestFlagPlaceholders: help writes a flag's first `backquoted` words as its
// value, so `--workspace hep workspaces list --json` read like a command.
// Every value placeholder is one word.
func TestFlagPlaceholders(t *testing.T) {
	var check func(command *cobra.Command)

	check = func(command *cobra.Command) {
		for _, child := range command.Commands() {
			check(child)
		}

		visit := func(flag *pflag.Flag) {
			if name, _ := pflag.UnquoteUsage(flag); strings.ContainsAny(name, " \t") {
				t.Errorf("%s --%s shows its value as %q", command.CommandPath(), flag.Name, name)
			}
		}

		command.LocalFlags().VisitAll(visit)
		command.PersistentFlags().VisitAll(visit)
	}

	check(cli.New(&cli.Env{}))
}
