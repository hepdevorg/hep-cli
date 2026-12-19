package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestBrainCaptureRefreshCannotBypassRevokedAccess(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			brainMemoryRequest(t, w, r, "capture")
			staleBrainCapture(w)

			return
		}

		brainMemoryRequest(t, w, r, "compare")
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"detail":"private draft","items":[{"title":"hidden neighbor"}]}`)
	})
	input := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment + `]}`

	out, stderr := brainExecute(t, env, input, exit.Auth, "capture", "--stdin", "--json")
	if calls.Load() != 2 || out != "" || strings.Contains(stderr, "hidden neighbor") ||
		strings.Contains(stderr, "private draft") {
		t.Fatal("revoked comparison access leaked content or caused a fallback write")
	}
}

func TestBrainCaptureMalformedComparisonDoesNotBecomeNoMatch(t *testing.T) {
	for _, response := range []string{
		`{"mode":"hybrid","comparison":"proof"}`,
		`{"mode":"hybrid","items":[]}`,
		`{"mode":"keyword_only","comparison":"proof","items":[` + brainCandidate + `,` + brainCandidate + `]}`,
	} {
		env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
			brainMemoryRequest(t, w, r, "compare")
			fmt.Fprint(w, response)
		})
		brainExecute(t, env, "{"+brainCapture+"}", exit.Failure, "capture", "--stdin", "--compare")
	}
}

func TestBrainCaptureDoesNotLoopWhenComparisonKeepsChanging(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1, 3:
			brainMemoryRequest(t, w, r, "capture")
			staleBrainCapture(w)
		case 2:
			brainMemoryRequest(t, w, r, "compare")
			fmt.Fprint(w, brainComparison)
		default:
			t.Error("continued retrying despite a second stale comparison")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	input := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment + `]}`
	brainExecute(t, env, input, exit.Conflict, "capture", "--stdin", "--json")

	if calls.Load() != 3 {
		t.Fatal("expected exactly one comparison refresh and retry")
	}
}
