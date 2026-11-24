package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func runContext(ctx context.Context, t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	var out, errs bytes.Buffer

	env := &cli.Env{
		Stdin:    strings.NewReader(""),
		Stdout:   &out,
		Stderr:   &errs,
		Source:   config.Source{"HOME": t.TempDir()},
		Terminal: func(any) bool { return false },
	}
	code = cli.Execute(ctx, env, args)

	return out.String(), errs.String(), code
}

func run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	return runContext(context.Background(), t, args...)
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

	const sentinel = "hep-v1-SENTINELsecret"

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

func TestJSONErrors(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"version", "--json", "extra"},
		{"version", "--json=1", "extra"},
		{"version", "--json=false", "--json", "extra"},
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
