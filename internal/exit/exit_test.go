package exit_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestCodeOf(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err  error
		want exit.Code
	}{
		{nil, exit.OK},
		{errors.New("boom"), exit.Failure},
		{exit.New(exit.Conflict, "edited"), exit.Conflict},
		{fmt.Errorf("install: %w", exit.New(exit.Auth, "no key")), exit.Auth},
		{fmt.Errorf("wait: %w", context.Canceled), exit.Interrupted},
		{exit.With(exit.Blocked, nil), exit.OK},
	}
	for _, c := range cases {
		if got := exit.CodeOf(c.err); got != c.want {
			t.Errorf("CodeOf(%v) = %d; want %d", c.err, got, c.want)
		}
	}
}

// The codes are a released contract (ADR 0001): changing a value breaks
// every script that branches on it.
func TestContractValues(t *testing.T) {
	t.Parallel()

	want := map[exit.Code]string{
		0:   "ok",
		1:   "failure",
		2:   "usage",
		3:   "not_found",
		4:   "conflict",
		5:   "auth",
		6:   "blocked",
		7:   "waiting",
		8:   "rejected",
		9:   "stale_capture",
		10:  "wrong_workspace",
		130: "interrupted",
	}
	for code, name := range want {
		if got := code.Name(); got != name {
			t.Errorf("Code(%d).Name() = %q; want %q", code, got, name)
		}
	}

	if exit.OK != 0 || exit.Failure != 1 || exit.Usage != 2 || exit.NotFound != 3 || exit.Conflict != 4 ||
		exit.Auth != 5 || exit.Blocked != 6 || exit.Waiting != 7 || exit.Rejected != 8 || exit.StaleCapture != 9 ||
		exit.WrongWorkspace != 10 || exit.Interrupted != 130 {
		t.Fatal("exit code values changed")
	}
}
