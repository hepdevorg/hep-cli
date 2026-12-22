package cli_test

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// twoEnvironments are the ways to name two environments, and oneTwice those to
// name one twice.
var (
	twoEnvironments = [][]string{
		{"--env", "qa", "--env", "prod"},
		{"--env", "qa", "--env=prod"},
		{"--env=prod", "--env", "qa"},
		{"--env", "qa", "--env", "prod", "--env", "qa"},
		{"--env", "qa", "--env", "prod", "--qa"},
		{"--qa", "--env", "prod"},
		{"--env=prod", "--qa"},
	}
	oneTwice = [][]string{
		{"--env", "qa", "--env", "qa"},
		{"--env", "qa", "--env=qa"},
		{"--env", "qa", "--qa"},
		{"--qa", "--env=qa"},
		{"--env", "qa", "--qa=false"},
	}
)

// TestTwoEnvironmentsStopBeforeCredentials: a permission rule for recall in one
// environment cannot read the other through a later flag, and the refusal
// comes before hep looks for a credential or sends anything.
func TestTwoEnvironmentsStopBeforeCredentials(t *testing.T) {
	t.Parallel()

	for _, flags := range twoEnvironments {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			t.Parallel()

			env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				t.Error("a request was sent")
				w.WriteHeader(http.StatusInternalServerError)
			})
			delete(env.Source, "HEP_BRAIN_API_KEY")

			env.Keyring = memRing{secrets: map[string]string{}, get: func(string) { t.Error("a credential was read") }}

			var stdout, stderr bytes.Buffer

			env.Stdout, env.Stderr = &stdout, &stderr

			code := cli.Execute(t.Context(), &env, append([]string{"brain", "recall"}, append(flags, "question")...))
			if code != int(exit.Usage) || stdout.Len() != 0 ||
				!strings.Contains(stderr.String(), "choose one environment") {
				t.Errorf("recall = %d, %q, %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

// TestOneEnvironmentTwice: naming the same environment again still works.
func TestOneEnvironmentTwice(t *testing.T) {
	t.Parallel()

	for _, flags := range oneTwice {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			t.Parallel()

			env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"text":"remembered"}`)
			})

			var stdout, stderr bytes.Buffer

			env.Stdout, env.Stderr = &stdout, &stderr

			code := cli.Execute(t.Context(), &env, append([]string{"brain", "recall"}, append(flags, "question")...))
			if code != 0 || stdout.String() != "remembered" {
				t.Errorf("recall = %d, %q, %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

// TestEveryCommandTakesOneEnvironment: each command with --env refuses two
// environments while it reads its arguments. The commands are only parsed,
// never run.
func TestEveryCommandTakesOneEnvironment(t *testing.T) {
	t.Parallel()

	parse := func(path, flags []string) error {
		command, _, err := cli.New(&cli.Env{}).Find(path)
		if err != nil {
			t.Fatal(err)
		}

		if err = command.ParseFlags(flags); err != nil {
			return command.FlagErrorFunc()(command, err)
		}

		return command.ValidateArgs(nil)
	}

	checked := 0

	var walk func(command *cobra.Command)

	walk = func(command *cobra.Command) {
		for _, child := range command.Commands() {
			walk(child)
		}

		if command.InheritedFlags().Lookup("env") == nil && command.LocalFlags().Lookup("env") == nil {
			return
		}

		checked++

		path := strings.Fields(command.CommandPath())[1:]

		for _, flags := range twoEnvironments {
			if err := parse(path, flags); exit.CodeOf(err) != exit.Usage ||
				!strings.Contains(err.Error(), "choose one environment") {
				t.Errorf("hep %s %s: %v", strings.Join(path, " "), strings.Join(flags, " "), err)
			}
		}

		// Another refusal can only be about missing arguments.
		for _, flags := range oneTwice {
			if err := parse(path, flags); err != nil && strings.Contains(err.Error(), "environment") {
				t.Errorf("hep %s %s: %v", strings.Join(path, " "), strings.Join(flags, " "), err)
			}
		}
	}

	walk(cli.New(&cli.Env{}))

	if checked < 50 {
		t.Errorf("only %d commands take --env", checked)
	}
}
