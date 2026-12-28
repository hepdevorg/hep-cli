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

const brainPromote = `{"operation_id":"` + brainOperation + `",` + brainSession + `}`

func TestBrainPromoteBindsUnmodifiedSourceToWiderComparison(t *testing.T) {
	const document = "---\ntitle: Amounts\n---\nUse minor units.\r\n"

	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1, 3:
			if r.Method != http.MethodGet || r.URL.Path != "/v1/vault"+brainItemPath {
				t.Error("promotion did not read the specified source")
			}

			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"4"`)
			fmt.Fprintf(w, `{"id":%q,"path":%q,"scope":{"path":"/teams/payments"},`+
				`"revision":4,"document":%q,"rendered_body":"not canonical"}`, brainItemID, brainItemPath, document)
		case 2:
			body := brainMemoryRequest(t, w, r, "compare")

			var draft map[string]string
			if sonic.Unmarshal(body, &draft) != nil || len(draft) != 2 || draft["document"] != document ||
				draft["path"] != "/company/learnings/amounts.md" {
				t.Error("comparison changed source bytes, target path or disclosed unrelated fields")
			}

			fmt.Fprint(w, brainComparison)
		case 4:
			body := brainMemoryRequest(t, w, r, "capture")

			var req map[string]any
			if err := sonic.Unmarshal(body, &req); err != nil {
				t.Error(err)
				return
			}

			if req["promoted_from"] != brainItemID || req["source_revision"] != 4.0 ||
				req["document"] != document || req["path"] != "/company/learnings/amounts.md" ||
				req["keep_local"] != true ||
				req["operation_id"] != brainOperation ||
				req["session_id"] != brainSessionID ||
				req["comparison"] != "new+/=" {
				t.Error("promotion failed to bind source, destination, proof, session or keep-local choice")
			}

			fmt.Fprint(w, brainRecorded)
		default:
			t.Error("unexpected promotion operation")
		}
	})
	args := []string{"capture", "--from", brainItemPath, "--to", "/company", "--keep-local", "--stdin", "--json"}

	out, _ := brainExecute(t, env, brainPromote, exit.Conflict, args...)
	if !strings.Contains(out, `"source_revision":4`) || strings.Contains(out, "Use minor units") || calls.Load() != 2 {
		t.Fatal("promotion guessed a relationship, omitted the pinned revision or exposed the draft")
	}

	input := strings.TrimSuffix(brainPromote, "}") + `,"source_revision":4,"comparison":"new+/=","considered":[` +
		brainJudgment + `]}`

	out, _ = brainExecute(t, env, input, exit.OK, args...)
	if !strings.Contains(out, `"status":"recorded"`) || calls.Load() != 4 {
		t.Fatal("promotion did not finish capture")
	}
}

// A draft of its own beside --from, or a promotion's flags without it, is
// refused: hep never drops one of them and captures the other.
func TestBrainPromoteTakesOneSource(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("a refused capture reached Brain") })

	for _, tc := range []struct {
		input string
		args  []string
	}{
		{"{" + brainCapture + "}", []string{"--from", brainItemPath, "--to", "/company"}},
		{brainPromote, []string{"--from", brainItemPath}},
		{brainPromote, []string{"--from", brainItemPath, "--to", "/me"}},
		{"{" + brainCapture + "}", []string{"--to", "/company"}},
		{"{" + brainCapture + "}", []string{"--if-match", `"4"`}},
		{"{" + brainCapture + "}", []string{"--keep-local"}},
	} {
		brainExecute(t, env, tc.input, exit.Usage, append([]string{"capture", "--stdin"}, tc.args...)...)
	}
}

func TestBrainPromoteDoesNotCompareAChangedSource(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != brainItemRoute {
			t.Error("promoted the wrong revision")
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"5"`)
		fmt.Fprintf(w, `{"id":%q,"path":%q,"scope":{"path":"/teams/payments"},"revision":5,"document":"new"}`,
			brainItemID, brainItemPath)
	})
	brainExecute(t, env, brainPromote, exit.Conflict, "capture", "--from", brainItemID, "--to", "/company", "--stdin",
		"--if-match", `"4"`)
}
