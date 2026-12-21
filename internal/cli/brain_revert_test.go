package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestBrainRevertPreviewRequiresOneSelectorAndCannotAuthorize(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "revert-preview")
		if string(body) != `{"session_id":"`+brainSessionID+`"}` {
			t.Error("unexpected preview selector")
		}

		fmt.Fprintf(w, `{"preview_id":"abc123","changes":[{"item_id":%q,"revision":1,"head_revision":2,`+
			`"action":"subsequent"}],"attestations":[],"findings":[],"dependencies":[],"exports":[],`+
			`"conflicts":["head changed"]}`, searchID)
	})
	out, _ := brainExecute(t, env, "", exit.OK, "revert-preview", "--session-id", brainSessionID)

	if !strings.Contains(out, "head changed") || !strings.Contains(out, searchID) ||
		!strings.Contains(out, "subsequent") {
		t.Error("lost subsequent edits or conflict details")
	}

	input := `{"session_id":"` + brainSessionID + `"}`

	out, _ = brainExecute(t, env, input, exit.OK, "revert-preview", "--stdin", "--json")
	if !strings.Contains(out, `"preview_id":"abc123"`) || !strings.Contains(out, `"head_revision":2`) {
		t.Error("lost the exact preview")
	}

	for _, args := range [][]string{
		{"revert-preview"},
		{"revert-preview", "--person", searchID, "--session-id", brainSessionID},
		{"revert-preview", "--since", "2026-01-01T00:00:00Z"},
		{"revert-preview", "--person", "not-a-uuid"},
		{"revert-preview", "--stdin", "--dream-run-id", searchID},
		{"api", "POST", "/v1/revert", "--stdin"},
	} {
		brainExecute(t, env, input, exit.Usage, args...)
	}

	brainExecute(t, env, `{"session_id":"`+brainSessionID+`","confirm":true}`, exit.Usage, "revert-preview", "--stdin")
}
