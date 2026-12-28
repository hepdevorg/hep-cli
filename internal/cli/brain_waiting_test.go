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
	waitingLaterID    = "00000000-0000-7000-8000-0000000000d4"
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
				`"rejected_before":true,"why":"uses","console_url":"https://app.qa.hep.dev/brain/vault?review=1&id=%s"}],`+
				`"next_cursor":"page2"}`, waitingEntryID, waitingEntryID, waitingEntryID)

			return
		}

		if query.Get("cursor") != "page2" {
			t.Error("second page lost the cursor")
		}

		fmt.Fprintf(w, `{"items":[{"type":"proposal","id":%q,"path":"/company/learnings/oxlint.md","scope_id":%q,`+
			`"kind":"learning","action":"create","state":"pending","created_at":"2026-12-23T11:00:00Z",`+
			`"objections":0,"evidence":0,"rejected_before":false,"why":"approvals",`+
			`"console_url":"javascript:alert(1)"},`+
			// A type and action newer than hep, and a link hiding terminal controls.
			`{"type":"suggestion","id":%q,"path":"/company/learnings/later.md","scope_id":%q,"kind":"learning",`+
			`"action":"rename","state":"waiting","created_at":"2026-12-23T12:00:00Z","objections":0,"evidence":0,`+
			`"rejected_before":false,"why":"older_version",`+
			`"console_url":"https://app.qa.hep.dev/brain/vault?review=1&id=\u009b31m\u202e"}]}`,
			waitingProposalID, waitingEntryID, waitingLaterID, waitingEntryID)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--kind", "decision", "--action", "create")
	for _, want := range []string{
		// Main's QA run: titles repeat across projects, so the path follows.
		waitingEntryID + "  create decision entry  OJ websites\\x1b[31m · /company/decisions/0041-oj-websites.md " +
			"(provisional)",
		"Waiting because agents haven't used it enough yet; 2 open objections; 1 piece of evidence given by " +
			"agents; a person rejected it before.",
		"`hep brain show " + waitingEntryID + " --env qa` says what agents' uses still need.",
		"Decide in the console: https://app.qa.hep.dev/brain/vault?review=1&id=" + waitingEntryID,
		waitingProposalID + "  create learning proposed change  /company/learnings/oxlint.md (pending)",
		"Waiting because it waits for approvals.",
		"Decide in the Brain console (Brain gave no link).",
		waitingLaterID + "  change learning item  /company/learnings/later.md (waiting)",
		"Waiting because it hasn't been compared with the entry now in force.",
		"hep never decides. People decide in the Brain console: a workspace owner or admin for any of these, " +
			"and maintainers for proposed changes.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	if strings.Contains(out, "\x1b") || strings.Contains(out, "javascript:") || strings.Contains(out, "\u009b") ||
		strings.Contains(out, "\u202e") || strings.Count(out, "Brain gave no link") != 2 {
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

	if out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--kind", "decision"); !strings.Contains(out,
		"Nothing that matches these filters") {
		t.Errorf("empty filtered list: %s", out)
	}

	// A Brain from before brains#90 has no list: say where to look instead.
	status.Store(http.StatusNotFound)

	if _, stderr := brainExecute(t, env, "", exit.NotFound, "waiting"); !strings.Contains(stderr,
		"use the Brain console") {
		t.Errorf("older Brain: %s", stderr)
	}

	// The list names entries too, which are no proposals: say how to read one.
	if _, stderr := brainExecute(t, env, "", exit.NotFound, "waiting", waitingEntryID); !strings.Contains(stderr,
		"`hep brain show "+waitingEntryID+" --env qa`") {
		t.Errorf("an entry's ID: %s", stderr)
	}

	for _, args := range [][]string{
		{"--action", "accept"},
		{"--kind", "rule"},
		{"not-an-id"},
		{waitingProposalID, "--all"},
		{waitingProposalID, "--action", "update"},
	} {
		brainExecute(t, env, "", exit.Usage, append([]string{"waiting"}, args...)...)
	}
}

// --all adds every proposed change, decided ones too, as Brain has them, and
// keeps the filters: Brain has none by kind for proposals.
func TestBrainWaitingAllAddsDecidedProposals(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.URL.Path == "/v1/waiting" && r.URL.Query().Get("pending") == "1":
			fmt.Fprintf(w, `{"items":[{"type":"entry","id":%q,"path":"/company/learnings/a.md","kind":"learning",`+
				`"action":"create","state":"provisional","why":"uses"}]}`, waitingEntryID)
		case r.URL.Path == "/v1/proposals" && !r.URL.Query().Has("kind"):
			fmt.Fprintf(w, `{"proposals":[{"id":%q,"action":"update","state":"rejected","kind":"learning",`+
				`"title":"Turned down","reason":"Too broad","changes_requested":0},{"id":%q,"action":"delete",`+
				`"state":"accepted","kind":"decision","title":"Done","changes_requested":0}]}`,
				waitingProposalID, waitingLaterID)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--all")
	for _, want := range []string{waitingEntryID, "Turned down  rejected", "Done  accepted"} {
		if !strings.Contains(out, want) {
			t.Errorf("waiting --all lacks %q:\n%s", want, out)
		}
	}

	out, _ = brainExecute(t, env, "", exit.OK, "waiting", "--all", "--kind", "learning", "--json")
	if !strings.Contains(out, `"items":[{`) || !strings.Contains(out, `"proposals":[{`) ||
		!strings.Contains(out, `"reason":"Too broad"`) || strings.Contains(out, waitingLaterID) {
		t.Errorf("waiting --all --kind learning --json: %s", out)
	}

	// Nobody proposes a confirmation.
	out, _ = brainExecute(t, env, "", exit.OK, "waiting", "--all", "--action", "confirm", "--json")
	if !strings.Contains(out, `"proposals":[]`) {
		t.Errorf("waiting --all --action confirm --json: %s", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "waiting", "--json")
	if strings.Contains(out, "proposals") {
		t.Errorf("waiting --json: %s", out)
	}
}

// A Brain that doesn't list what waits still has its proposals: --all shows
// them, and says that the rest is missing instead of that nothing waits.
func TestBrainWaitingAllWithAnOlderBrain(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/proposals" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"code":"not_found"}`)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"proposals":[{"id":%q,"action":"update","state":"pending","kind":"learning",`+
			`"title":"Still here","changes_requested":0}]}`, waitingProposalID)
	})

	out, stderr := brainExecute(t, env, "", exit.OK, "waiting", "--all")
	if !strings.Contains(out, "Still here") || strings.Contains(out, "Nothing waits") ||
		!strings.Contains(stderr, "doesn't list what waits yet") {
		t.Errorf("waiting --all: %s%s", out, stderr)
	}

	out, stderr = brainExecute(t, env, "", exit.OK, "waiting", "--all", "--json")
	if !strings.Contains(out, `"proposals":[{`) || strings.Contains(out, "items") ||
		!strings.Contains(stderr, "doesn't list what waits yet") {
		t.Errorf("waiting --all --json: %s%s", out, stderr)
	}
}
