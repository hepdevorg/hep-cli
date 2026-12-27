package cli_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Catches a reply that goes to the wrong note or revision, and an agent never
// told how to reply.
func TestApprovalsReply(t *testing.T) {
	t.Parallel()

	f := proposedFixture(t, inOmp())
	f.said = func(int64, url.Values) (int, string) {
		answer := answerJSON(
			decisionID,
			f.revision(),
			"changes_requested",
			"1. On the button: Bigger\n2. Here: More space",
			0,
		)

		return http.StatusOK, answersJSON(
			strings.Replace(answer, `"image_count":0`, `"image_count":0,"note_count":2`, 1),
		)
	}

	out, errs, code := f.run("approvals", "answers")
	if want := "hep approvals reply " + proposalID + " --env qa --done " + decisionID + ":1="; code != int(exit.OK) ||
		!strings.Contains(out, want) {
		t.Fatalf("exit %d, no %q in\n%s\n%s", code, want, out, errs)
	}

	f.received()

	path := "/v1/proposals/" + proposalID
	f.answers = map[string]string{
		"GET " + path: `{"id":"` + proposalID + `","state":"open","title":"Checkout","current_revision":"` + f.revision() +
			`","version":1,"revisions":[]}`,
		"PUT " + path + "/revisions/" + f.revision() + "/replies": `{}`,
	}

	out, errs, code = f.run("approvals", "reply", proposalID, "--done", decisionID+":1=It is 20 px = bigger. ",
		"--ask", decisionID+":2=Between the rows?")
	if code != int(exit.OK) || !strings.Contains(out, "Replied to 2 note(s)") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}

	calls := f.received()
	want := `{"replies":[{"note":"` + decisionID + `:1","kind":"done","text":"It is 20 px = bigger."},{"note":"` +
		decisionID + `:2","kind":"question","text":"Between the rows?"}]}`

	if last := calls[len(calls)-1]; last.method != http.MethodPut || string(last.body) != want {
		t.Errorf("sent %s %s, want %s", last.method, last.body, want)
	}
}

// Catches a reply sent without a note it could show on.
func TestApprovalsReplyNamesNotes(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)

	for name, args := range map[string][]string{
		"no reply":        nil,
		"no number":       {"--done", decisionID + "=x"},
		"no text":         {"--done", decisionID + ":1= "},
		"number zero":     {"--ask", decisionID + ":0=x"},
		"twice on a note": {"--done", decisionID + ":1=x", "--ask", decisionID + ":1=y"},
	} {
		if _, _, code := f.run(
			append([]string{"approvals", "reply", proposalID}, args...)...); code != int(
			exit.Usage,
		) {
			t.Errorf("%s: exit %d", name, code)
		}
	}

	if calls := f.received(); len(calls) != 0 {
		t.Errorf("asked hepos Approvals: %+v", calls)
	}
}
