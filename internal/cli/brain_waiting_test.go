package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	waitingEntryID    = "00000000-0000-7000-8000-0000000000a1"
	waitingProposalID = "00000000-0000-7000-8000-0000000000b2"
)

// The last word belongs to people (brains#90): hep lists what waits for a
// person, why, and where to decide; it never decides.
func TestBrainWaitingListsWhyAndWhereToDecide(t *testing.T) {
	t.Parallel()

	var pages atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/waiting" || query.Get("pending") != "1" ||
			query.Get("kind") != "decision" || query.Get("action") != "create" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}

		w.Header().Set("Content-Type", "application/json")

		if pages.Add(1)%2 == 1 {
			if query.Get("cursor") != "" {
				t.Error("first page sent a cursor")
			}

			fmt.Fprintf(w, `{"items":[{"type":"entry","id":%q,"title":"OJ websites\u001b[31m","path":`+
				`"/company/decisions/0041-oj-websites.md","scope_id":%q,"kind":"decision","action":"create",`+
				`"state":"provisional","created_at":"2026-12-23T10:00:00Z","objections":2,"evidence":1,`+
				`"rejected_before":true,"why":"uses","console_url":"https://brain.qa.hep.dev/w/1/entries/%s"}],`+
				`"next_cursor":"page2"}`, waitingEntryID, waitingEntryID, waitingEntryID)

			return
		}

		if query.Get("cursor") != "page2" {
			t.Error("second page lost the cursor")
		}

		fmt.Fprintf(w, `{"items":[{"type":"proposal","id":%q,"path":"/company/learnings/oxlint.md","scope_id":%q,`+
			`"kind":"learning","action":"create","state":"pending","created_at":"2026-12-23T11:00:00Z",`+
			`"objections":0,"evidence":0,"rejected_before":false,"why":"approvals","required":2,"approvals":1,`+
			`"console_url":"javascript:alert(1)"}]}`, waitingProposalID, waitingEntryID)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--kind", "decision", "--action", "create")
	for _, want := range []string{
		waitingEntryID + "  create decision entry  OJ websites",
		"Waiting because agents haven't used it enough yet; 2 open objections; 1 piece of evidence given by " +
			"agents; a person rejected it before.",
		"Decide in the console: https://brain.qa.hep.dev/w/1/entries/" + waitingEntryID,
		waitingProposalID + "  create learning proposed change  /company/learnings/oxlint.md (pending)",
		"Waiting because it waits for approvals (1 of 2).",
		"Decide in the Brain console (Brain gave no link).",
		"hep never decides. An owner or admin decides each one in the Brain console.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	if strings.Contains(out, "\x1b") || strings.Contains(out, "javascript:") {
		t.Errorf("printed a control character or an unsafe link:\n%s", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "waiting", "--kind", "decision", "--action", "create", "--json")
	if !strings.Contains(out, `"items":[`) || !strings.Contains(out, waitingEntryID) ||
		!strings.Contains(out, waitingProposalID) {
		t.Errorf("--json lost items: %s", out)
	}
}

func TestBrainWaitingEmptyUnknownAndInvalid(t *testing.T) {
	t.Parallel()

	var status atomic.Int32

	status.Store(http.StatusOK)

	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		if status.Load() == http.StatusNotFound {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":"not_found"}`)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"items":[]}`)
	})

	if out, _ := brainExecute(t, env, "", exit.OK, "waiting"); !strings.Contains(out, "Nothing waits for a person") {
		t.Errorf("empty list: %s", out)
	}

	// A Brain from before brains#90 has no list: say where to look instead.
	status.Store(http.StatusNotFound)

	if _, stderr := brainExecute(t, env, "", exit.NotFound, "waiting"); !strings.Contains(stderr,
		"hep brain proposals list") {
		t.Errorf("older Brain: %s", stderr)
	}

	brainExecute(t, env, "", exit.Usage, "waiting", "--action", "accept")
	brainExecute(t, env, "", exit.Usage, "waiting", "--kind", "rule")
}
