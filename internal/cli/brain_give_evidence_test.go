package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const giveEvidenceInput = `{"item_id":"` + searchID + `","revision":3,` + brainSession + `,"evidence":[` +
	givenCommit + `]}`

// Brain's evidence-required change: evidence for an entry that waits is sent
// as given, and hep says how many pieces the entry has now.
func TestBrainGiveEvidenceSendsItAsGiven(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "evidence")

		var got map[string]any
		if sonic.Unmarshal(body, &got) != nil || got["item_id"] != searchID || got["revision"] != 3.0 ||
			!strings.Contains(fmt.Sprint(got["evidence"]), "The fix landed") {
			t.Errorf("evidence changed on the way: %s", body)
		}

		fmt.Fprintf(w, `{"item_id":%q,"revision":3,"evidence":2}`, searchID)
	})

	out, _ := brainExecute(t, env, giveEvidenceInput, exit.OK, "report", "--as", "support", "--stdin")
	if !strings.Contains(out, "Brain recorded your evidence for "+searchID+" (revision 3); its current text now "+
		"has 2 pieces.") ||
		!strings.Contains(out, "hep never decides") {
		t.Errorf("out=%s", out)
	}

	out, _ = brainExecute(t, env, giveEvidenceInput, exit.OK, "report", "--as", "support", "--stdin", "--json")
	if !strings.Contains(out, `"evidence":2`) {
		t.Errorf("--json=%s", out)
	}
}

func TestBrainGiveEvidenceChecksItsShape(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("a malformed request reached Brain") })

	for _, input := range []string{
		`{"item_id":"` + searchID + `","revision":3,` + brainSession + `}`,
		`{"item_id":"` + searchID + `","revision":0,` + brainSession + `,"evidence":[` + givenCommit + `]}`,
		`{"item_id":"x","revision":3,` + brainSession + `,"evidence":[` + givenCommit + `]}`,
		`{"item_id":"` + searchID + `","revision":3,` + brainSession + `,"evidence":[]}`,
		strings.TrimSuffix(giveEvidenceInput, "}") + `,"action":"update"}`,
	} {
		brainExecute(t, env, input, exit.Usage, "report", "--as", "support", "--stdin")
	}
}

// Each refusal says what happened and that nothing was saved; a 404, which
// Brain sends alike for a missing entry and a missing route, names both.
func TestBrainGiveEvidenceRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		status     int
		code       exit.Code
		want       string
	}{
		// Brain answers a missing entry and an unknown route alike (its ErrorHandler): hep names both causes.
		{
			"no such entry or older Brain", `{"status":404,"code":"not_found"}`, http.StatusNotFound, exit.NotFound,
			"no shared entry with that item_id that you can read, or this Brain can't take evidence",
		},
		{"older Brain 405", `{"status":405,"code":"not_found"}`, http.StatusMethodNotAllowed, exit.Blocked, "can't take evidence for a waiting entry yet"},
		{
			"no longer waits", `{"code":"invalid_transition","detail":"You gave 16 of 16."}`, http.StatusConflict,
			exit.Conflict, "16 from one person and 32 in all, for one text of an entry",
		},
		{"moved", `{"code":"stale_revision"}`, http.StatusConflict, exit.Conflict, "changed since you read it"},
		{
			"cites itself", `{"code":"invalid_evidence","problems":[{"field":"evidence[0].ref","message":"x"}]}`,
			http.StatusUnprocessableEntity, exit.Usage, "the entry may already have that piece",
		},
		{"unsafe", `{"code":"quarantined"}`, http.StatusUnprocessableEntity, exit.Usage, "something unsafe in the evidence"},
		{
			// The scanner names the field it refused, as for a capture.
			"unsafe field", `{"code":"quarantined","problems":[{"field":"evidence[0].ref",` +
				`"message":"looks like a phone number"}]}`,
			http.StatusUnprocessableEntity, exit.Usage, "\n  evidence[0].ref: looks like a phone number",
		},
		{"stopped Brain", `{"code":"pilot_stopped"}`, http.StatusServiceUnavailable, exit.Blocked, "hepos Brain is stopped"},
		{"server error", `{"code":"internal_error"}`, http.StatusInternalServerError, exit.Failure, "Give it again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				brainMemoryRequest(t, w, r, "evidence")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})

			_, stderr := brainExecute(t, env, giveEvidenceInput, tc.code, "report", "--as", "support", "--stdin")
			if calls.Load() != 1 || !strings.Contains(stderr, tc.want) {
				t.Errorf("%d calls, stderr: %s", calls.Load(), stderr)
			}
		})
	}
}
