package cli_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	proposeID    = "00000000-0000-7000-8000-0000000000e5"
	proposeInput = `{"item_id":"` + searchID + `","revision":3,"action":"update",` +
		`"document":"---\ntitle: Amounts\nenforcement: mandatory\n---\nUse minor units.\n",` + brainSession +
		`,"evidence":[` + givenCommit + `]}`
)

// brains#91: an agent proposes a change to mandatory guidance with the
// evidence for it; people decide it in the console.
func TestBrainProposeSendsTheProposalAndWaits(t *testing.T) {
	t.Parallel()

	const link = "https://app.qa.hep.dev/brain/proposals/" + proposeID

	var keys []string

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "proposals")

		var got map[string]any
		if sonic.Unmarshal(body, &got) != nil || got["item_id"] != searchID || got["revision"] != 3.0 ||
			got["action"] != "update" || !strings.Contains(fmt.Sprint(got["evidence"]), "The fix landed") {
			t.Errorf("proposal changed on the way: %s", body)
		}

		key, ok := got["idempotency_key"].(string)
		if !ok {
			t.Error("the proposal had no idempotency_key")
		}

		keys = append(keys, key)

		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"id":%q,"state":"pending","required":2,"floors":[],"console_url":%q}`, proposeID, link)
	})

	out, _ := brainExecute(t, env, proposeInput, exit.Waiting, "propose", "--stdin")
	if !strings.Contains(out, "Brain proposal "+proposeID+" (pending)") ||
		!strings.Contains(out, "hep never decides") ||
		!strings.Contains(out, "hep brain proposals show "+proposeID) ||
		!strings.Contains(out, "Decide in the console: "+link+"\n") {
		t.Errorf("out=%s", out)
	}

	withKey := strings.TrimSuffix(proposeInput, "}") + `,"idempotency_key":"retry-1"}`

	out, _ = brainExecute(t, env, withKey, exit.Waiting, "propose", "--stdin", "--json")
	if !strings.Contains(out, `"id":"`+proposeID+`"`) || !strings.Contains(out, `"console_url":"`+link+`"`) {
		t.Errorf("--json: %s", out)
	}

	if len(keys) != 2 || keys[0] == "" || keys[1] != "retry-1" {
		t.Errorf("idempotency keys sent: %q", keys)
	}
}

// A proposal hep can tell is incomplete never reaches Brain.
func TestBrainProposeChecksItsShape(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("an invalid proposal reached Brain") })

	base := `"item_id":"` + searchID + `","revision":3,` + brainSession
	for _, tc := range []struct{ name, input, want string }{
		{"no evidence", `{` + base + `,"action":"delete"}`, "a proposal needs evidence"},
		{"empty evidence", `{` + base + `,"action":"delete","evidence":[]}`, "give one to 8"},
		{"update without document", `{` + base + `,"action":"update","evidence":[` + givenCommit + `]}`, "complete document"},
		{
			"delete with document", `{` + base + `,"action":"delete","document":"x","evidence":[` + givenCommit + `]}`,
			"only an update takes a document",
		},
		{"unknown action", `{` + base + `,"action":"suspend","evidence":[` + givenCommit + `]}`, "update, delete or restore"},
		{"no revision", `{"item_id":"` + searchID + `",` + brainSession + `,"action":"delete","evidence":[` +
			givenCommit + `]}`, "the revision you read"},
		{"short commit", `{` + base + `,"action":"delete","evidence":[{"type":"commit","repo":"a/b","ref":"abc",` +
			`"supports":"x"}]}`, "full 40-character"},
		{"key with a space", `{` + base + `,"action":"delete","idempotency_key":"my key","evidence":[` +
			givenCommit + `]}`, "idempotency_key"},
		{
			"unknown field", `{` + base + `,"action":"delete","reason":"x","evidence":[` + givenCommit + `]}`,
			"only the fields it takes",
		},
	} {
		if _, stderr := brainExecute(t, env, tc.input, exit.Usage, "propose", "--stdin"); !strings.Contains(stderr,
			tc.want) {
			t.Errorf("%s: stderr lacks %q: %s", tc.name, tc.want, stderr)
		}
	}
}

// Brain's refusals say what to do and are never retried: a change people
// already turned down, bad evidence, and a Brain without proposals.
func TestBrainProposeRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body string
		status     int
		code       exit.Code
		want       []string
	}{
		{
			"rejected", `{"code":"rejected","rejected":{"id":"` + proposeID + `","path":"/company/learnings/amounts.md",` +
				`"by_role":"owner","at":"2026-12-22T08:00:00Z","reason":"Keep it advisory; use ` + "`hep publish push`" +
				`."}}`, http.StatusConflict,
			exit.Conflict,
			[]string{
				// The person's words stay as they wrote them; hep's own command
				// runs where this one ran.
				"A change to /company/learnings/amounts.md was rejected by a workspace owner on 2026-12-22, " +
					"saying: Keep it advisory; use `hep publish push`. Read it with `hep brain proposals show " +
					proposeID + " --env qa`.",
				"Nothing was saved", "new since the rejection",
				// brains#91 bc47eb0: new to the entry and to every rejected request like it.
				"not cited for the entry or for any rejected request like this one, and not the entry itself",
				"Otherwise leave it.",
			},
		},
		{
			// brains#91 bc47eb0: the same author's request for this version still waits.
			"already asked", `{"code":"exists"}`, http.StatusConflict, exit.Conflict,
			[]string{"you already asked for such a change", "nothing new was saved", "hep brain proposals list"},
		},
		{
			"evidence required", `{"code":"evidence_required","problems":[{"field":"evidence"}]}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{"Brain needs evidence for this proposal (evidence)", "nothing was saved"},
		},
		{
			"not found", `{"code":"not_found"}`, http.StatusNotFound, exit.NotFound,
			[]string{"no shared entry with that item_id", "nothing was saved", "hep brain show"},
		},
		{
			"not in force", `{"code":"invalid_transition"}`, http.StatusConflict, exit.Conflict,
			[]string{"isn't in force", "nothing was saved", "action restore"},
		},
		{
			"invalid evidence", `{"code":"invalid_evidence","problems":[{"field":"evidence[0].repo"}]}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{"Brain refused the evidence (evidence[0].repo)", "nothing was saved"},
		},
		{
			"older Brain", `{"code":"method_not_allowed"}`, http.StatusMethodNotAllowed, exit.Blocked,
			[]string{"can't take proposals with evidence yet", "nothing was saved", "hep brain edit"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				brainMemoryRequest(t, w, r, "proposals")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})

			_, stderr := brainExecute(t, env, proposeInput, tc.code, "propose", "--stdin")
			if calls.Load() != 1 {
				t.Errorf("sent %d times", calls.Load())
			}

			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}

			if strings.Contains(stderr, "undo") || strings.Contains(stderr, "..") {
				t.Errorf("stderr offers an undo or doubles a full stop: %s", stderr)
			}
		})
	}
}

// brains#103: mandatory guidance written directly from outside the console,
// with any sign-in, is refused with evidence_required and no problems; hep
// points at propose or the console instead of blaming the Markdown.
func TestBrainWriteOfMandatoryGuidanceNeedsAProposal(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"evidence_required","detail":"Use POST /v1/proposals."}`)
	})

	_, stderr := brainExecute(t, env, "rule", exit.Usage, "write", "/company/learnings/amounts.md", "--if-match",
		`"4"`)
	if !strings.Contains(stderr, "from outside the Brain console only as a proposal with evidence") ||
		!strings.Contains(stderr, "or change it in the Brain console") || !strings.Contains(stderr,
		"hep brain propose --stdin") || strings.Contains(stderr, "frontmatter") ||
		strings.Contains(stderr, "POST /v1/proposals") {
		t.Errorf("stderr: %s", stderr)
	}
}

// Review of hep-cli#211: evidence missing from a field (a capture sent
// through `hep brain api`) names the field; only a refusal without problems
// points at propose.
func TestBrainAPIEvidenceRequiredNamesTheField(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"evidence_required","problems":[{"field":"considered[2].evidence","message":"x"}]}`)
	})

	_, stderr := brainExecute(t, env, `{}`, exit.Usage, "api", "POST", "/v1/capture", "--stdin")
	if !strings.Contains(stderr, "Brain needs evidence for this proposal (considered[2].evidence)") ||
		strings.Contains(stderr, "hep brain propose") {
		t.Errorf("stderr: %s", stderr)
	}
}

// QA check of hep-cli#211 against brains#91: a proposal without evidence sent
// through `hep brain api` is refused with invalid_evidence; hep said "the
// Markdown document".
func TestBrainAPIInvalidEvidenceIsNotTheDocument(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"status":422,"code":"invalid_evidence","detail":"Give at least one piece of evidence."}`)
	})

	_, stderr := brainExecute(t, env, `{}`, exit.Usage, "api", "POST", "/v1/proposals", "--stdin")
	if !strings.Contains(stderr, "Brain refused the evidence") || strings.Contains(stderr, "Markdown") {
		t.Errorf("stderr: %s", stderr)
	}
}

// Review of hep-cli#211: when the answer is lost, the proposal may have been
// recorded; hep says so and gives the key that retries it safely.
func TestBrainProposeWithALostAnswer(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		brainMemoryRequest(t, w, r, "proposals")

		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			err = conn.Close()
		}

		if err != nil {
			t.Error(err)
		}
	})

	withKey := strings.TrimSuffix(proposeInput, "}") + `,"idempotency_key":"try-7"}`

	_, stderr := brainExecute(t, env, withKey, exit.Failure, "propose", "--stdin")
	if !strings.Contains(stderr, "couldn't tell whether Brain recorded the proposal") ||
		!strings.Contains(stderr, `"idempotency_key": "try-7"`) {
		t.Errorf("lost answer: %s", stderr)
	}

	// A proxy's 504 leaves the outcome as unknown.
	gateway := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		brainMemoryRequest(t, w, r, "proposals")
		w.WriteHeader(http.StatusGatewayTimeout)
	})

	_, stderr = brainExecute(t, gateway, withKey, exit.Failure, "propose", "--stdin")
	if !strings.Contains(stderr, "couldn't tell whether Brain recorded the proposal") ||
		!strings.Contains(stderr, `"idempotency_key": "try-7"`) {
		t.Errorf("504: %s", stderr)
	}
}
