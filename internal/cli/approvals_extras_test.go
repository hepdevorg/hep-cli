package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Catches a change that drops what it did not name or can't remove
// anything, and an agent that can't see whether its webhook was reached.
func TestApprovalsUpdate(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	path := "PATCH /v1/proposals/" + proposalID
	f.answers = map[string]string{path: `{"proposal_id":"` + proposalID + `","metadata":{"build":"813","a":"1"},` +
		`"webhook":{"origin":"https://ci.example.com","last_call":{"event":"approved","state":"pending","attempts":2,` +
		`"status":503}}}`}

	out, errs, code := f.run("approvals", "update", proposalID, "--metadata", "build=813", "--metadata", "old=")
	if code != int(exit.OK) || !strings.Contains(out, "Metadata: a=1\nMetadata: build=813\n"+
		"Webhook: https://ci.example.com (approved: pending, 2 attempt(s), HTTP 503)\n") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}

	if _, errs, code = f.run("approvals", "update", proposalID, "--webhook", ""); code != int(exit.OK) {
		t.Fatalf("removing the webhook: exit %d %s", code, errs)
	}

	var sent []string

	for _, call := range f.received() {
		if call.method == http.MethodPatch {
			sent = append(sent, string(call.body))
		}
	}

	if want := `{"metadata":{"build":"813","old":""}} {"webhook_url":""}`; strings.Join(sent, " ") != want {
		t.Errorf("sent %s, want %s", strings.Join(sent, " "), want)
	}

	for name, args := range map[string][]string{
		"nothing":        nil,
		"no value":       {"--metadata", "build"},
		"a key twice":    {"--metadata", "a=1", "--metadata", "a=2"},
		"a plain URL":    {"--webhook", "http://ci.example.com"},
		"not a full URL": {"--webhook", "ci.example.com"},
	} {
		if _, _, code := f.run(
			append([]string{"approvals", "update", proposalID}, args...)...); code != int(
			exit.Usage,
		) {
			t.Errorf("%s: exit %d", name, code)
		}
	}
}

// Catches a proposal submitted without what the agent attached to it.
func TestApprovalsProposeAttachesExtras(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	if out, errs, code := f.run("approvals", "propose", f.bundle, "--metadata", "build=812", "--webhook",
		"https://ci.example.com/hooks?token=1"); code != int(exit.OK) {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}

	calls := 0

	for _, call := range f.received() {
		if call.method != http.MethodPut || !strings.Contains(call.path, "/revisions/") {
			continue
		}

		calls++

		if body := string(call.body); !strings.Contains(body, `"metadata":{"build":"812"}`) ||
			!strings.Contains(body, `"webhook_url":"https://ci.example.com/hooks?token=1"`) {
			t.Errorf("submitted %.200s", body)
		}
	}

	if calls == 0 {
		t.Error("nothing was submitted")
	}
}
