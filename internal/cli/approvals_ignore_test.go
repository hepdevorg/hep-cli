package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Catches --undo ignoring again, and a refused workspace key passed off as
// an ignored proposal.
func TestApprovalsIgnore(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	path := "/v1/proposals/" + proposalID + "/ignore"
	f.answers["PUT "+path] = `{"proposal_id":"` + proposalID + `","ignored":true}`
	f.answers["DELETE "+path] = `{"proposal_id":"` + proposalID + `","ignored":false}`

	out, errs, code := f.run("approvals", "ignore", proposalID)
	if code != int(exit.OK) || !strings.HasPrefix(out, "Ignoring "+proposalID) {
		t.Errorf("ignore exit %d: %s %s", code, out, errs)
	}

	out, errs, code = f.run("approvals", "ignore", proposalID, "--undo", "--json")
	if code != int(exit.OK) || decodeJSON(t, out)["ignored"] != false {
		t.Errorf("ignore --undo exit %d: %s %s", code, out, errs)
	}

	var sent []string

	for _, call := range f.received() {
		if call.path == path {
			sent = append(sent, call.method)
		}
	}

	if strings.Join(sent, " ") != "PUT DELETE" {
		t.Errorf("sent %v; want a PUT, then a DELETE", sent)
	}

	f.answers["PUT "+path] = `{"code":"person_required","detail":"Only a signed-in person can do this."}`
	f.status["PUT "+path] = http.StatusForbidden

	if out, _, code = f.run("approvals", "ignore", proposalID); code == int(exit.OK) || out != "" {
		t.Errorf("a refused key: exit %d, %s", code, out)
	}
}
