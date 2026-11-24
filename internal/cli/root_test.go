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

func run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	var out, errs bytes.Buffer

	env := &cli.Env{
		Stdin:    strings.NewReader(""),
		Stdout:   &out,
		Stderr:   &errs,
		Source:   config.Source{"HOME": t.TempDir()},
		Terminal: func(any) bool { return false },
	}
	code = cli.Execute(context.Background(), env, args)

	return out.String(), errs.String(), code
}

func TestVersion(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := run(t, "version")
	if code != 0 || !strings.HasPrefix(stdout, "hep dev (commit ") || stderr != "" {
		t.Fatalf("version = %q, %q, %d", stdout, stderr, code)
	}

	stdout, _, code = run(t, "version", "--json")

	var info struct {
		Version  string `json:"version"`
		Platform string `json:"platform"`
	}

	if code != 0 || sonic.UnmarshalString(stdout, &info) != nil || info.Version != "dev" || info.Platform == "" {
		t.Fatalf("version --json = %q, %d", stdout, code)
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"no-such-command"},
		{"version", "--no-such-flag"},
		{"version", "extra"},
	} {
		_, stderr, code := run(t, args...)
		if code != int(exit.Usage) || !strings.HasPrefix(stderr, "hep: ") {
			t.Fatalf("%q = %d, %q; want exit %d", args, code, stderr, exit.Usage)
		}
	}
}

func TestJSONErrors(t *testing.T) {
	t.Parallel()

	_, stderr, code := run(t, "version", "--json", "extra")

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}

	if code != int(exit.Usage) || sonic.UnmarshalString(stderr, &body) != nil || body.Error.Code != "usage" {
		t.Fatalf("--json error = %q, %d", stderr, code)
	}
}
