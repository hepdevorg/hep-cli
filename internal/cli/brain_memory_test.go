package cli_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainUse = `"item_id":"` + searchID + `","revision":5,` + brainSession
	brainRun = `,"project_id":"` + brainOperation + `","task_id":"` + brainSessionID + `"`
	brainRef = `,"evidence":[{"type":"command","repo":"org/accounts","ref":"run-9","result":"failed"}]`
)

func TestBrainEvidenceReceiptDoesNotExposeTallies(t *testing.T) {
	for _, tc := range []struct{ name, as, extra string }{
		{"attest", "used", brainRun + `,"outcome":"disputed"` + brainRef},
		{"attest", "used", brainRun + `,"outcome":"inconclusive"`},
		{"challenge", "dispute", brainRun + brainRef},
		{"challenge", "dispute", brainRun + `,"attestation_id":"` + searchID + `"` + brainRef},
		{"findings", "", brainRef},
		{"resolve-objection", "resolve", `,"objection_id":"` + searchID + `","action":"void"` + brainRef},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := "{" + brainUse + tc.extra + "}"

			args := []string{"findings", "--stdin"}
			if tc.as != "" {
				args = []string{"report", "--as", tc.as, "--stdin"}
			}

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				body := brainMemoryRequest(t, w, r, tc.name)
				if string(body) != input {
					t.Error("evidence request changed in transit")
				}

				fmt.Fprint(w, `{"id":"`+searchID+`","counted":false,"reason":"historical","tally":17}`)
			})

			out, _ := brainExecute(t, env, input, exit.OK, append(args, "--json")...)
			if !strings.Contains(out, `"counted":false`) || !strings.Contains(out, "historical") ||
				strings.Contains(out, "tally") {
				t.Fatal("wrong evidence receipt")
			}

			out, _ = brainExecute(t, env, input, exit.OK, args...)
			if !strings.Contains(out, searchID) || !strings.Contains(out, "false") ||
				!strings.Contains(out, "historical") {
				t.Fatal("text receipt lost count decision or reason")
			}
		})
	}
}

func TestBrainActivityResumesSameWindow(t *testing.T) {
	const since = "2026-01-02T10:30:00+01:00"

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "activity")

		var req struct {
			Since  string `json:"since"`
			Cursor string `json:"cursor"`
			Limit  int    `json:"limit"`
		}
		if sonic.Unmarshal(body, &req) != nil || req.Since != since || req.Limit != 8 || req.Cursor != "more+/=" {
			t.Error("activity window, limit or cursor changed")
		}

		fmt.Fprintf(w, `{"items":[{"id":%q,"item_id":%q,"revision":2,"event":"challenge","at":%q}],`+
			`"next_cursor":"next+/="}`, searchID, brainOperation, since)
	})
	out, _ := brainExecute(t, env, "", exit.OK, "activity", "--since", since, "--cursor", "more+/=", "--limit", "8")

	for _, field := range []string{searchID, brainOperation, "revision 2", "challenge", "(2026-01-02T09:30:00Z)", "Next cursor: next+/="} {
		if !strings.Contains(out, field) {
			t.Errorf("activity omitted %s", field)
		}
	}

	input := `{"since":"` + since + `","limit":8,"cursor":"more+/="}`

	out, _ = brainExecute(t, env, input, exit.OK, "activity", "--stdin", "--json")
	if !strings.Contains(out, `"next_cursor":"next+/="`) {
		t.Error("activity lost its next cursor")
	}
}

func TestBrainCompareSupportsOnlyAuthorizedPOST(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "compare")
		if !strings.Contains(string(body), `"document":"private draft\n"`) {
			t.Error("comparison lost Markdown")
		}

		fmt.Fprint(w, brainComparison)
	})
	input := "{" + brainDraft + "}"

	for _, args := range [][]string{{"compare"}, {"api", "POST", "/v1/compare"}} {
		out, _ := brainExecute(t, env, input, exit.OK, append(args, "--stdin", "--json")...)
		if !strings.Contains(out, `"comparison":"new+/="`) || !strings.Contains(out, `"keyword_rank":2`) ||
			strings.Contains(out, "private draft") {
			t.Fatal("comparison lost its proof or rank")
		}
	}

	out, _ := brainExecute(t, env, "private draft\n", exit.OK, "compare", "--stdin", "--path",
		"/projects/accounts/learnings/expiry.md")
	if !strings.Contains(out, "First difference at body line 1") || strings.Contains(out, "private draft") {
		t.Error("comparison failed to show a difference without echoing the draft")
	}

	brainExecute(t, env, "", exit.Usage, "api", "GET", "/v1/compare")
	brainExecute(t, env, input, exit.Usage, "api", "POST", "/v1/mcp/compare", "--stdin")
	brainExecute(t, env, input, exit.Usage, "api", "POST", "/v1/capture?workspace=x", "--stdin")
}

func TestBrainMemoryRejectsUnsafeOrIncompleteInputBeforeDispatch(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unsafe or incomplete request reached Brain")
	})

	for _, args := range [][]string{
		{"activity", "--since", "2026-01-02"},
		{"activity", "--limit", "0"},
		{"activity", "--limit", "101"},
		{"activity", "--stdin", "--cursor", "mixed"},
		{"capture", "private draft"},
		{"report", "--as", "used"},
		{"report", "--as", "support"},
	} {
		brainExecute(t, env, "{}", exit.Usage, args...)
	}

	// What a report is must be said: the operations differ in who may do them.
	used := "{" + brainUse + brainRun + `,"outcome":"upheld"` + brainRef + "}"
	for _, args := range [][]string{{"report", "--stdin"}, {"report", "--as", "attest", "--stdin"}} {
		if _, stderr := brainExecute(t, env, used, exit.Usage, args...); !strings.Contains(stderr,
			"--as used, dispute, resolve or support") {
			t.Errorf("%q = %s", args, stderr)
		}
	}

	for _, tc := range []struct{ command, input string }{
		{"compare", `{"document":"private draft"}`},
		{"compare", "{" + brainDraft + `,"workspace_id":"private draft"}`},
		{"compare", "{" + brainDraft + "}{}"},
		{"compare", strings.Repeat("x", 1<<20+1)},
		{"compare", "\xff"},
		{"capture", strings.Replace("{"+brainCapture+"}", "learnings", "decisions", 1)},
		{"capture", "{" + brainCapture + `,"considered":[` + brainJudgment + `]}`},
		{"capture", "{" + brainCapture + `,"comparison":"a","considered":[{"id":"` + searchID +
			`","revision":3,"relationship":"contests"}]}`},
		{"report --as used", "{" + brainUse + brainRun + `,"outcome":"upheld"}`},
		{"report --as dispute", "{" + brainUse + brainRef + "}"},
		{"report --as support", "{" + brainUse + brainRef + "}"},
		{"findings", "{" + brainUse + brainRef + `,"access_token":"private draft"}`},
		{"report --as resolve", "{" + brainUse + brainRef + `,"action":"void"}`},
		{"findings", "{" + brainUse +
			strings.Replace(brainRef, `"repo":`, `"url":"https://u:p@example.org","repo":`, 1) + "}"},
		{"activity", `{"limit":0}`},
		{"activity", `{"limit":101}`},
	} {
		out, stderr := brainExecute(t, env, tc.input, exit.Usage,
			append(strings.Fields(tc.command), "--stdin", "--json")...)
		if out != "" || strings.Contains(stderr, "private draft") {
			t.Fatal("rejected memory request was echoed")
		}
	}

	env.Terminal = func(any) bool { return true }
	brainExecute(t, env, "{"+brainCapture+"}", exit.Usage, "capture", "--stdin")
}

// Catches: a person sign-in sending a machine finding, which Brain only accepts from an
// automation key, instead of refusing it locally.
func TestBrainFindingsRefusePersonSignInBeforeRequest(t *testing.T) {
	f := newFixture(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a person's machine finding reached Brain")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.mustRun("", "--qa", "login")

	out, stderr, code := f.run("{"+brainUse+brainRef+"}", "--qa", "brain", "findings", "--stdin")
	if code != int(exit.Auth) || out != "" || !strings.Contains(stderr, "automation key") {
		t.Fatalf("exit %d, want %d: %q", code, exit.Auth, stderr)
	}
}
