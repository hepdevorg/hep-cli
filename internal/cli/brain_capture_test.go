package cli_test

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainSessionID = "00000000-0000-7000-8000-000000000002"
	brainOperation = "00000000-0000-7000-8000-000000000003"
	brainSession   = `"session_id":"` + brainSessionID + `","harness":"omp","model":"agent"`
	brainDraft     = `"path":"/projects/accounts/learnings/expiry.md","document":"private draft\n"`
	brainCapture   = brainDraft + `,"operation_id":"` + brainOperation + `",` + brainSession
	brainCandidate = `{"id":"` + searchID + `","revision":3,"path":"/company/learnings/a.md",` +
		`"title":"Old rule","body":"Check\u001b[2J expiry","score":{"keyword_rank":2,"rrf":0.02}}`
	brainComparison = `{"mode":"keyword_only","comparison":"new+/=","items":[` + brainCandidate + `]}`
	brainJudgment   = `{"id":"` + searchID + `","revision":3,"relationship":"contests","counterexample":"run 4"}`
	brainRecorded   = `{"status":"recorded","id":"` + brainOperation + `","revision":1,"next_action":"verify"}`
)

func brainMemoryRequest(t *testing.T, w http.ResponseWriter, r *http.Request, path string) []byte {
	t.Helper()

	body, err := io.ReadAll(r.Body)
	if err != nil || r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/"+path ||
		r.Header.Get("Content-Type") != "application/json" || strings.Contains(string(body), brainFixtureKey) {
		t.Error("incorrect Brain memory request")
	}

	w.Header().Set("Content-Type", "application/json")

	return body
}

func staleBrainCapture(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusConflict)
	fmt.Fprint(w, `{"code":"stale_comparison","detail":"`+brainFixtureKey+`","items":[{"title":"hidden neighbor"}]}`)
}

func TestBrainCaptureRefusalsKeepTheirMeaning(t *testing.T) {
	for _, tc := range []struct {
		code, expect string
		status       int
	}{
		{"stale_revision", "changed since you read it", http.StatusConflict},
		{"overlay_conflict", "conflicting vault change", http.StatusConflict},
		{"idempotency_key_reused", "already used this idempotency key", http.StatusUnprocessableEntity},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var calls atomic.Int32

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				brainMemoryRequest(t, w, r, "capture")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"code":%q}`, tc.code)
			})
			input := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment + `]}`

			_, stderr := brainExecute(t, env, input, exit.Conflict, "capture", "--stdin")
			if calls.Load() != 1 || !strings.Contains(stderr, tc.expect) {
				t.Fatalf("calls=%d, expected %q in %q", calls.Load(), tc.expect, stderr)
			}
		})
	}
}

func TestBrainCaptureRefreshPreservesDraftAndJudgment(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		step := calls.Add(1)
		if step == 2 {
			body := brainMemoryRequest(t, w, r, "compare")
			if string(body) != "{"+brainDraft+"}" {
				t.Error("comparison lost the draft or exposed write-only fields")
			}

			fmt.Fprint(w, brainComparison)

			return
		}

		body := brainMemoryRequest(t, w, r, "capture")

		var capture struct {
			Operation  string `json:"operation_id"`
			Session    string `json:"session_id"`
			Document   string `json:"document"`
			Comparison string `json:"comparison"`
			Considered []struct {
				ID             string `json:"id"`
				Revision       int    `json:"revision"`
				Relationship   string `json:"relationship"`
				Counterexample string `json:"counterexample"`
			} `json:"considered"`
		}
		if sonic.Unmarshal(body, &capture) != nil || capture.Operation != brainOperation ||
			capture.Session != brainSessionID || capture.Document != "private draft\n" || len(capture.Considered) != 1 ||
			capture.Considered[0].ID != searchID || capture.Considered[0].Revision != 3 ||
			capture.Considered[0].Relationship != "contests" || capture.Considered[0].Counterexample != "run 4" {
			t.Error("retry changed the draft, operation or classification")
		}

		if step == 1 && capture.Comparison == "old" {
			staleBrainCapture(w)

			return
		}

		if step != 3 || capture.Comparison != "new+/=" {
			t.Error("wrong proof or unbounded retry")
		}

		fmt.Fprint(w, brainRecorded)
	})
	input := "{" + brainCapture + `,"comparison":"old","considered":[` + brainJudgment + `]}`

	out, _ := brainExecute(t, env, input, exit.OK, "capture", "--stdin", "--json")
	if calls.Load() != 3 || !strings.Contains(out, `"status":"recorded"`) || strings.Contains(out, "private") {
		t.Fatal("did not return just the authorized receipt")
	}

	entries, err := os.ReadDir(env.AccountHome)
	if err != nil || len(entries) != 0 {
		t.Error("capture should not need a local draft or retry cache")
	}
}

func TestBrainCaptureChangedNeighborsNeedExplicitJudgment(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			brainMemoryRequest(t, w, r, "capture")
			staleBrainCapture(w)

			return
		}

		brainMemoryRequest(t, w, r, "compare")
		fmt.Fprintf(w, `{"mode":"hybrid","comparison":"fresh","items":[%s,%s]}`,
			strings.Replace(brainCandidate, searchID, brainSessionID, 1), brainCandidate)
	})
	input := "{" + brainCapture + `,"comparison":"expired","considered":[` + brainJudgment +
		`,{"id":"` + brainSessionID + `","revision":2,"relationship":"duplicate"},` +
		`{"id":"` + brainOperation + `","revision":1,"relationship":"unrelated"}]}`
	out, stderr := brainExecute(t, env, input, exit.Conflict, "capture", "--stdin", "--json")

	var retry struct {
		Status     string `json:"status"`
		Comparison string `json:"comparison"`
		Items      []struct {
			ID string `json:"id"`
		} `json:"items"`
		Considered []struct {
			ID             string `json:"id"`
			Counterexample string `json:"counterexample"`
		} `json:"considered"`
	}
	if calls.Load() != 2 || sonic.UnmarshalString(out, &retry) != nil || retry.Status != "needs_reconsideration" ||
		retry.Comparison != "fresh" || len(retry.Items) != 2 || retry.Items[0].ID != brainSessionID ||
		len(
			retry.Considered,
		) != 1 || retry.Considered[0].ID != searchID || retry.Considered[0].Counterexample != "run 4" ||
		strings.Contains(out+stderr, "private draft") || strings.Contains(out+stderr, "hidden neighbor") {
		t.Fatal("changed or removed classifications survived, or unchanged work was lost")
	}
}

func TestBrainAssistedCaptureNeverGuesses(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			brainMemoryRequest(t, w, r, "compare")
			fmt.Fprint(w, brainComparison)
		case 2:
			brainMemoryRequest(t, w, r, "compare")
			fmt.Fprint(w, `{"mode":"hybrid","comparison":"empty","items":[]}`)
		case 3:
			body := brainMemoryRequest(t, w, r, "capture")
			if !strings.Contains(string(body), `"comparison":"empty"`) {
				t.Error("no-match capture dropped its proof")
			}

			fmt.Fprint(w, brainRecorded)
		default:
			t.Error("unexpected capture call")
		}
	})
	input := "{" + brainCapture + "}"
	out, _ := brainExecute(t, env, input, exit.Conflict, "capture", "--stdin", "--compare")

	if calls.Load() != 1 || !strings.Contains(out, "keyword_only") || !strings.Contains(out, "Old rule") ||
		strings.Contains(out, "\x1b") || strings.Contains(out, "cosine") {
		t.Fatal("unsafe, guessed or incomplete comparison")
	}

	out, _ = brainExecute(t, env, input, exit.OK, "capture", "--stdin", "--compare")
	if calls.Load() != 3 || !strings.Contains(out, "recorded") || !strings.Contains(out, "verify") {
		t.Fatal("no-match comparison did not complete capture")
	}
}

func TestBrainIsolatedCaptureNeverProbesNeighbors(t *testing.T) {
	var calls atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "capture")
		if strings.Contains(string(body), `"comparison"`) {
			t.Error("invented comparison")
		}

		if calls.Add(1) == 1 {
			staleBrainCapture(w)

			return
		}

		fmt.Fprint(w, `{"status":"isolated","id":"`+searchID+`","revision":1,"next_action":"compare",`+
			`"items":[{"title":"hidden neighbor"}]}`)
	})
	input := "{" + brainCapture + "}"

	out, stderr := brainExecute(t, env, input, exit.Conflict, "capture", "--stdin", "--json")
	if out != "" || strings.Contains(stderr, "hidden neighbor") {
		t.Fatal("write-only conflict disclosed neighbors")
	}

	out, _ = brainExecute(t, env, input, exit.OK, "capture", "--stdin", "--json")
	if calls.Load() != 2 || !strings.Contains(out, `"status":"isolated"`) || strings.Contains(out, "hidden neighbor") {
		t.Fatal("isolation performed a read or exposed neighbor metadata")
	}
}

func TestBrainCaptureSaysWherePeopleDecide(t *testing.T) {
	t.Parallel()

	const link = "https://app.qa.hep.dev/brain/vault?review=1&id=" + brainOperation

	for _, tc := range []struct{ name, status, url, text, json string }{
		{"waits", "recorded", link, "People decide it in the console: " + link + "\n", `"console_url":"` + link + `"`},
		{
			"links an entry that waits", "linked", link, "People decide it in the console: " + link + "\n",
			`"console_url":"` + link + `"`,
		},
		{"no link", "recorded", "", "", ""},
		{"unsafe link", "recorded", "javascript:alert(1)", "", ""},
		{"escape codes", "recorded", link + "\\u001b[2J", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				brainMemoryRequest(t, w, r, "capture")
				fmt.Fprintf(w, `{"status":%q,"id":%q,"revision":1,"next_action":"verify","console_url":"%s"}`,
					tc.status, brainOperation, tc.url)
			})
			input := "{" + brainCapture + `,"comparison":"proof"}`

			out, _ := brainExecute(t, env, input, exit.OK, "capture", "--stdin")
			if want := tc.status + "  " + brainOperation + "  revision 1\nNext: verify\n" + tc.text; out != want {
				t.Errorf("text %q, want %q", out, want)
			}

			out, _ = brainExecute(t, env, input, exit.OK, "capture", "--stdin", "--json")
			if tc.json == "" && strings.Contains(out, "console_url") || !strings.Contains(out, tc.json) {
				t.Errorf("JSON %s, want %s", out, tc.json)
			}
		})
	}
}
