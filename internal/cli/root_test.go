package cli_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func runContext(ctx context.Context, t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	var out, errs bytes.Buffer

	home := t.TempDir()
	env := &cli.Env{
		Stdin:       strings.NewReader(""),
		Stdout:      &out,
		Stderr:      &errs,
		Source:      config.Source{"HOME": home},
		AccountHome: home,
		Keyring:     memRing{secrets: map[string]string{}},
		Terminal:    func(any) bool { return false },
	}
	code = cli.Execute(ctx, env, args)

	return out.String(), errs.String(), code
}

func run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	return runContext(context.Background(), t, args...)
}

// A command run from a test Env without an AccountHome fails before it can
// resolve the OS account home, where the person's real sign-ins live.
func TestCommandsNeverReachTheRealAccountHome(t *testing.T) {
	for _, args := range [][]string{
		{"logout", "--env", "qa"},
		{"brain", "ls", "--env", "qa"},
		{"status"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			defer func() {
				if got := recover(); got != cli.ErrRealAccountHome {
					t.Fatalf("recovered %v; want the account home guard", got)
				}
			}()

			cli.Execute(t.Context(), &cli.Env{
				Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
				Source: config.Source{"HOME": t.TempDir()}, Keyring: memRing{secrets: map[string]string{}},
				Terminal: func(any) bool { return false },
			}, args)
			t.Fatal("the command ran without an account home and never reached the guard")
		})
	}
}

// Decisions of the owner of hepos, 27 December 2026: these are not hep's.
func TestCommandsHepLeavesToTheConsoles(t *testing.T) {
	t.Parallel()

	paths := [][]string{{"chat"}}
	for _, name := range []string{
		"defaults", "estimate", "history", "policy", "queue", "review", "review-reason", "run", "series", "stop",
	} {
		paths = append(paths, []string{"brain", "dream-" + name})
	}

	for _, path := range paths {
		for _, args := range [][]string{path, append([]string{"help"}, path...)} {
			if stdout, stderr, code := run(t, args...); code != int(exit.Usage) || stdout != "" {
				t.Errorf("hep %s = %d: %s%s; want an unknown command", strings.Join(args, " "), code, stdout, stderr)
			}
		}
	}
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestVersion(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"version"}, {"--version"}} {
		stdout, stderr, code := run(t, args...)
		if code != 0 || !strings.HasPrefix(stdout, "hep dev (commit ") || stderr != "" {
			t.Fatalf("%q = %q, %q, %d", args, stdout, stderr, code)
		}
	}

	for _, args := range [][]string{{"version", "--json"}, {"--version", "--json"}, {"version", "--json=1"}} {
		stdout, _, code := run(t, args...)

		var info struct {
			Version  string `json:"version"`
			Platform string `json:"platform"`
		}

		if code != 0 || sonic.UnmarshalString(stdout, &info) != nil || info.Version != "dev" || info.Platform == "" {
			t.Fatalf("%q = %q, %d", args, stdout, code)
		}
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"no-such-command"},
		{"version", "--no-such-flag"},
		{"version", "extra"},
		{"help", "no-such-command"},
		{"help", "version", "extra"},
		{"--json=maybe"},
	} {
		stdout, stderr, code := run(t, args...)
		if code != int(exit.Usage) || !strings.HasPrefix(stderr, "hep: ") || strings.Count(stderr, "\n") != 1 ||
			stdout != "" {
			t.Fatalf("%q = %d, %q, %q; want exit %d with one diagnostic", args, code, stdout, stderr, exit.Usage)
		}
	}
}

func TestHelp(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"help"}, {"help", "version"}, {"--help"}, {}} {
		stdout, stderr, code := run(t, args...)
		if code != 0 || !strings.Contains(stdout, "Usage:") || stderr != "" {
			t.Fatalf("%q = %q, %q, %d", args, stdout, stderr, code)
		}
	}
}

// A secret pasted in the wrong place must not be echoed back in errors.
func TestErrorsNeverEchoArguments(t *testing.T) {
	t.Parallel()

	const sentinel = "hep_SENTINELsecret"

	for _, args := range [][]string{
		{sentinel},
		{"version", sentinel},
		{"version", "--json=" + sentinel},
		{"version", "-x" + sentinel},
		{"version", "--" + sentinel},
		{"help", sentinel},
	} {
		for _, mode := range [][]string{nil, {"--json"}} {
			stdout, stderr, code := run(t, append(append([]string{}, mode...), args...)...)
			if code == 0 || strings.Contains(stdout, "SENTINEL") || strings.Contains(stderr, "SENTINEL") {
				t.Fatalf("%q %q = %d, %q, %q: the argument leaked or was accepted", mode, args, code, stdout, stderr)
			}
		}
	}
}

// Every command, current and future, refuses a stray argument without
// echoing it, and the hidden completion handlers are refused outright.
func TestNoCommandEchoesArguments(t *testing.T) {
	t.Parallel()

	const sentinel = "hep_SENTINELsecret"

	var paths [][]string

	var walk func(command *cobra.Command, path []string)

	walk = func(command *cobra.Command, path []string) {
		paths = append(paths, path)

		for _, child := range command.Commands() {
			walk(child, append(append([]string{}, path...), child.Name()))
		}
	}
	walk(cli.New(&cli.Env{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard}), nil)

	paths = append(paths, []string{"__complete"}, []string{"__completeNoDesc"}, []string{"--json", "__complete"})

	for _, path := range paths {
		args := append([]string{}, path...)
		want := exit.Usage

		if len(path) == 2 && path[0] == "todo" {
			switch path[1] {
			case "ask", "claim", "create", "search", "show", "update":
				// Fill the allowed slot before adding the stray argument.
				args = append(args, "TODO-1")
			case "wait":
				// Wait accepts more item IDs; missing credentials must fail closed.
				want = exit.Auth
			}
		}

		if len(path) == 2 && path[0] == "key" {
			args = append(args, "todo")
		}

		if len(path) == 2 && path[0] == "workspaces" && path[1] == "use" {
			args = append(args, "Acme")
		}

		if len(path) == 2 && path[0] == "projects" && path[1] == "update" {
			args = append(args, "console")
		}

		if len(path) == 1 && path[0] == "claude" {
			// Every argument is Claude Code's; without claude on PATH none starts.
			want = exit.NotFound
		}

		if len(path) > 1 && path[0] == "brain" {
			slots := map[string]int{
				"ls": 1, "cat": 1, "edit": 1, "write": 1, "show": 1, "scope show": 1,
				"recall": 1, "search": 1, "related": 1, "promote": 1, "retire": 1, "restore": 1, "confirm": 1,
				"api":                     2,
				"render-credential issue": 1, "render-credential revoke": 2,
				"import obsidian": 1, "import repo": 1, "import adr": 1,
				"proposals show": 1, "proposals comment": 1, "proposals withdraw": 1,
			}[strings.Join(path[1:], " ")]
			for range slots {
				args = append(args, "x")
			}
		}

		if len(path) > 1 && path[0] == "flows" {
			// Fill every argument slot, so the sentinel is the stray one.
			slots := map[string]int{
				"get": 1, "pull": 1, "push": 1, "validate": 1, "version": 1, "test": 2, "promote": 2, "rollback": 1,
				"run": 1, "runs": 1, "logs": 1, "cancel": 1, "triggers": 1, "add": 1, "rm": 2, "pause": 2,
				"resume": 2, "set": 1, "budgets": 1, "clear": 1,
			}[path[len(path)-1]]
			if path[len(path)-1] == "rm" && path[1] == "secrets" {
				slots = 1
			}

			for range slots {
				args = append(args, "x")
			}
		}

		if len(path) == 2 && path[0] == "publish" {
			slots := map[string]int{
				"push": 2, "access": 1, "history": 1, "get": 1, "fetch": 1, "restore": 1, "unpublish": 1, "search": 1,
				"open": 1,
			}[path[1]]
			for range slots {
				args = append(args, "x")
			}
		}

		if strings.Join(path, " ") == "alpha arena webhook delete" {
			args = append(args, "x")
		}

		if len(path) == 2 && path[0] == "history" {
			for range map[string]int{"search": 1, "show": 3, "quote": 2}[path[1]] {
				args = append(args, "1")
			}
		}

		stdout, stderr, code := run(t, append(args, sentinel)...)
		if strings.Contains(stdout, "SENTINEL") || strings.Contains(stderr, "SENTINEL") {
			t.Fatalf("%q echoed the argument: %q %q", path, stdout, stderr)
		}

		if len(path) > 0 && path[len(path)-1] != "help" && code != int(want) {
			t.Fatalf("%q with an extra argument = %d; want exit %d", path, code, want)
		}
	}
}

func TestJSONErrors(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"version", "--json", "extra"},
		{"version", "--json=1", "extra"},
		{"version", "--json=false", "--json", "extra"},
		{"--json", "__complete", "version"},
	} {
		stdout, stderr, code := run(t, args...)

		var body errorBody
		if code != int(exit.Usage) || stdout != "" || sonic.UnmarshalString(stderr, &body) != nil ||
			body.Error.Code != "usage" {
			t.Fatalf("%q = %q, %q, %d", args, stdout, stderr, code)
		}
	}

	_, stderr, _ := run(t, "version", "--json", "--json=false", "extra")
	if !strings.HasPrefix(stderr, "hep: ") {
		t.Fatalf("the last --json wins: %q", stderr)
	}
}

func TestCancelledExitsInterrupted(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, args := range [][]string{{"version"}, {"version", "--json"}} {
		stdout, stderr, code := runContext(ctx, t, args...)
		if code != int(exit.Interrupted) || stdout != "" || stderr == "" {
			t.Fatalf("%q = %q, %q, %d; want exit %d", args, stdout, stderr, code, exit.Interrupted)
		}
	}
}
