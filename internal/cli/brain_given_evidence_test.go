package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	givenCommit = `{"type":"commit","repo":"hepdevorg/brains","ref":"0123456789abcdef0123456789abcdef01234567",` +
		`"supports":"The fix landed in this commit."}`
	givenLink = `{"type":"link","url":"https://go.dev/doc/go1.26","at":"2026-12-20T10:00:00Z",` +
		`"supports":"The release notes say so."}`
	givenRun = `{"type":"check_run","repo":"hepdevorg/hep-cli","ref":"51416899059","supports":"CI ran it green."}`
	// evidenceCapture backs the capture and the judgment that contests a match.
	evidenceCapture = "{" + brainCapture + `,"comparison":"old","evidence":[` + givenCommit + `,` + givenLink +
		`],"considered":[{"id":"` + searchID + `","revision":3,"relationship":"contests","counterexample":"run 4",` +
		`"evidence":[` + givenRun + `]}]}`
)

// The burden of evidence is with agents (brains#90): what an agent proposes
// carries a checkable reference and a sentence on how it supports it. hep
// sends the evidence exactly as given.
func TestBrainCaptureSendsEvidenceAsGiven(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body := brainMemoryRequest(t, w, r, "capture")

		var got, want map[string]any
		if sonic.Unmarshal(body, &got) != nil || sonic.UnmarshalString(evidenceCapture, &want) != nil ||
			fmt.Sprint(got["evidence"]) != fmt.Sprint(want["evidence"]) ||
			fmt.Sprint(got["considered"]) != fmt.Sprint(want["considered"]) {
			t.Errorf("evidence changed on the way: %s", body)
		}

		fmt.Fprint(w, brainRecorded)
	})

	out, stderr := brainExecute(t, env, evidenceCapture, exit.OK, "capture", "--stdin", "--json")
	if !strings.Contains(out, `"status":"recorded"`) || strings.Contains(out, "evidence_recorded") ||
		strings.Contains(stderr, "evidence") {
		t.Errorf("out=%s stderr=%s", out, stderr)
	}
}

// Evidence hep can tell is malformed never reaches Brain, and the refusal
// names the piece and what counts.
func TestBrainCaptureChecksEvidenceShape(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("malformed evidence reached Brain") })

	piece := func(fields string) string { return `{` + fields + `,"supports":"It shows this."}` }
	many := strings.TrimSuffix(strings.Repeat(givenRun+",", 9), ",")

	for _, tc := range []struct{ name, evidence, want string }{
		{"empty", `[]`, "give one to 8"},
		{"too many", `[` + many + `]`, "give one to 8"},
		{"not a GitHub repository", `[` + piece(`"type":"pr","repo":"gitlab.com/a/b/c","ref":"3"`) + `]`, "repository on GitHub"},
		{"GitHub file as link", `[` + piece(`"type":"link","url":"https://github.com/a/b/blob/main/x.go"`) + `]`, "own type"},
		{"GitHub run as link", `[` + piece(`"type":"link","url":"https://github.com/a/b/actions/runs/9"`) + `]`, "own type"},
		{"GitHub raw file as link", `[` + piece(`"type":"link","url":"https://www.github.com./a/b/raw/main/x"`) + `]`, "own type"},
		{
			"pr and issue with one number", `[` + piece(`"type":"pr","repo":"a/b","ref":"3"`) + `,` +
				piece(`"type":"issue","repo":"a/b","ref":"#3"`) + `]`, "repeats evidence[0]",
		},
		{"short commit", `[` + piece(`"type":"commit","repo":"a/b","ref":"0123456"`) + `]`, "full 40-character"},
		{"pr name", `[` + piece(`"type":"pr","repo":"a/b","ref":"main"`) + `]`, "use its number"},
		{"file without commit", `[` + piece(`"type":"file","repo":"a/b","ref":"README.md"`) + `]`, "path@commit"},
		{"link with query", `[` + piece(`"type":"link","url":"https://example.com/a?token=1"`) + `]`, "without a query"},
		{"GitHub pull as link", `[` + piece(`"type":"link","url":"https://github.com/a/b/pull/3"`) + `]`, "own type"},
		{"entry without revision", `[` + piece(`"type":"entry","ref":"`+searchID+`"`) + `]`, "id@revision"},
		{"no repository", `[` + piece(`"type":"check_run","ref":"7"`) + `]`, "repository on GitHub"},
		{"run by name", `[` + piece(`"type":"check_run","repo":"a/b","ref":"build"`) + `]`, "run's number"},
		{"GitHub API as link", `[` + piece(`"type":"link","url":"https://api.github.com/repos/a/b"`) + `]`, "own type"},
		{"raw GitHub as link", `[` + piece(`"type":"link","url":"https://raw.githubusercontent.com/a/b/x"`) + `]`, "own type"},
		{"GitHub pulls as link", `[` + piece(`"type":"link","url":"https://github.com/a/b/pulls/3"`) + `]`, "own type"},
		{
			"run as number and address", `[` + piece(`"type":"check_run","repo":"a/b","ref":"42"`) + `,` +
				piece(`"type":"check_run","repo":"a/b","ref":"https://github.com/a/b/actions/runs/42/job/99"`) + `]`,
			"repeats evidence[0]",
		},
		{
			"one entry at two revisions", `[` + piece(`"type":"entry","ref":"`+searchID+`@2"`) + `,` +
				piece(`"type":"entry","ref":"`+searchID+`@3"`) + `]`, "repeats evidence[0]",
		},
		{
			"one pr in two spellings", `[` + piece(`"type":"pr","repo":"git@github.com:A/B.git","ref":"#012"`) + `,` +
				piece(`"type":"issue","repo":"a/b","ref":"https://github.com/a/b/pull/12"`) + `]`, "repeats evidence[0]",
		},
		{"unknown type", `[` + piece(`"type":"rumor","ref":"x"`) + `]`, "use commit, pr"},
		{"no sentence", `[{"type":"pr","repo":"a/b","ref":"3","supports":" "}]`, "one sentence"},
		{"two lines", `[{"type":"pr","repo":"a/b","ref":"3","supports":"One.\nTwo."}]`, "one sentence"},
		{"bad time", `[` + piece(`"type":"pr","repo":"a/b","ref":"3","at":"yesterday"`) + `]`, "RFC 3339"},
		{
			"repeated", `[` + piece(`"type":"pr","repo":"a/b","ref":"#3"`) + `,` +
				piece(`"type":"pr","repo":"https://github.com/A/B","ref":"3"`) + `]`, "repeats evidence[0]",
		},
	} {
		input := "{" + brainCapture + `,"comparison":"old","evidence":` + tc.evidence + `}`

		_, stderr := brainExecute(t, env, input, exit.Usage, "capture", "--stdin")
		if !strings.Contains(stderr, tc.want) || !strings.Contains(stderr, "evidence") {
			t.Errorf("%s: stderr lacks %q: %s", tc.name, tc.want, stderr)
		}
	}

	// A judgment's evidence is checked too, and named by its place: a
	// contest takes at most seven pieces.
	eight := strings.TrimSuffix(strings.Repeat(givenRun+",", 8), ",")
	input := "{" + brainCapture + `,"comparison":"old","considered":[{"id":"` + searchID + `","revision":3,` +
		`"relationship":"contests","counterexample":"run 4","evidence":[` + eight + `]}]}`

	if _, stderr := brainExecute(t, env, input, exit.Usage, "capture", "--stdin"); !strings.Contains(stderr,
		"considered[0].evidence: give one to 7") {
		t.Errorf("judgment evidence: %s", stderr)
	}
}

// A command can name any repository; the GitHub kinds need owner/name, and
// Brain builds their address itself, so a url with a fragment is fine.
func TestBrainCaptureEvidenceRepositories(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		brainMemoryRequest(t, w, r, "capture")
		fmt.Fprint(w, brainRecorded)
	})

	// Spellings Brain reads: an SSH remote, a pr's or commit's address as its
	// ref, a run's address with a job path.
	evidence := `[{"type":"command","repo":"gitlab.example.com/team/tool","ref":"run-42","supports":"The run passed."},` +
		`{"type":"commit","repo":"https://github.com/HepDevOrg/Brains.git","ref":"0123456789ABCDEF0123456789abcdef01234567",` +
		`"supports":"It landed here."},{"type":"pr","repo":"hepdevorg/brains","ref":"90",` +
		`"url":"https://github.com/hepdevorg/brains/pull/90#issuecomment-1","supports":"The owner agreed there."},` +
		`{"type":"issue","repo":"git@github.com:hepdevorg/brains.git","ref":"https://github.com/hepdevorg/brains/issues/86",` +
		`"supports":"The owner asked for it."},{"type":"commit","repo":"hepdevorg/hep-cli",` +
		`"ref":"https://github.com/hepdevorg/hep-cli/commit/1111111111111111111111111111111111111111",` +
		`"supports":"The fix."},{"type":"check_run","repo":"hepdevorg/hep-cli",` +
		`"ref":"https://github.com/hepdevorg/hep-cli/actions/runs/7/job/9","supports":"Green."},` +
		// Brain tells statements of one session apart by their repo.
		`{"type":"person_statement","repo":"hepdevorg/brains","ref":"session-1","supports":"The owner said so."},` +
		`{"type":"person_statement","repo":"hepdevorg/hep-cli","ref":"session-1","supports":"And here."}]`
	brainExecute(t, env, "{"+brainCapture+`,"comparison":"old","evidence":`+evidence+`}`, exit.OK, "capture", "--stdin")
}

// Brain takes evidence on a contests judgment only; an unknown key in a piece
// is named.
func TestBrainCaptureEvidencePlaces(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("refused evidence reached Brain") })

	input := "{" + brainCapture + `,"comparison":"old","considered":[{"id":"` + searchID + `","revision":3,` +
		`"relationship":"refines","evidence":[` + givenRun + `]}]}`
	if _, stderr := brainExecute(t, env, input, exit.Usage, "capture", "--stdin"); !strings.Contains(stderr,
		"only a contests judgment takes evidence") {
		t.Errorf("refines evidence: %s", stderr)
	}

	input = "{" + brainCapture + `,"comparison":"old","evidence":[{"type":"pr","repo":"a/b","ref":"3",` +
		`"supports":"x","result":"passed"}]}`
	if _, stderr := brainExecute(t, env, input, exit.Usage, "capture", "--stdin"); !strings.Contains(stderr,
		"an evidence piece takes type, repo, ref, url, at and supports") {
		t.Errorf("unknown key: %s", stderr)
	}
}

// Agents back what they propose: today's Brain refuses the unknown evidence
// field, and hep then stops, saying nothing was saved. It never resends the
// capture without its evidence.
func TestBrainCaptureNeverDropsItsEvidence(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	// Today's Brain: strict JSON, so any unknown field is a 400.
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if body := brainMemoryRequest(t, w, r, "capture"); !strings.Contains(string(body), `"evidence"`) {
			t.Error("the capture was sent without its evidence")
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":"invalid_request"}`)
	})

	out, stderr := brainExecute(t, env, evidenceCapture, exit.Blocked, "capture", "--stdin", "--json")
	if calls.Load() != 1 || out != "" || !strings.Contains(stderr, "can't record evidence yet") ||
		!strings.Contains(stderr, "nothing was saved") || !strings.Contains(stderr, "leave evidence out yourself") {
		t.Errorf("calls=%d out=%q stderr=%s", calls.Load(), out, stderr)
	}

	// Left out by the caller, a capture goes as before, and a refused one is
	// never sent twice.
	calls.Store(0)

	failing := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		brainMemoryRequest(t, w, r, "capture")
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"code":"invalid_request"}`)
	})

	_, stderr = brainExecute(t, failing, "{"+brainCapture+`,"comparison":"old"}`, exit.Usage, "capture", "--stdin")
	if calls.Load() != 1 || strings.Contains(stderr, "evidence") {
		t.Errorf("a capture without evidence: %d sends, %s", calls.Load(), stderr)
	}
}

// Brain's refusals of evidence and of a rejected entry say what to do, name
// only checked fields, and are never retried.
func TestBrainEvidenceRefusalsSayWhatToDo(t *testing.T) {
	t.Parallel()

	const rejectedID = "00000000-0000-7000-8000-0000000000c3"

	for _, tc := range []struct {
		name, body string
		status     int
		code       exit.Code
		want       []string
		unwanted   []string
	}{
		{
			// Main: Brain's words on why are shown, made safe; a field name
			// that isn't plain is dropped.
			"invalid evidence",
			`{"code":"invalid_evidence","detail":"SERVER-DETAIL","problems":[{"field":"evidence[0].ref",` +
				`"message":"SERVER-MESSAGE\u001b[31m"},{"field":"evidence[1]\u001b[2J","message":"x"}]}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{
				"Brain refused the evidence (evidence[0].ref)", "nothing was saved", "checkable reference",
				"Brain says: SERVER-DETAIL", "\n  evidence[0].ref: SERVER-MESSAGE\\x1b[31m",
			},
			[]string{"\x1b", "evidence[1]"},
		},
		{
			// Words that repeat what the request sent are left out: the refused
			// value may be personal or secret.
			"repeats the value",
			`{"code":"invalid_evidence","detail":"0123456789abcdef0123456789abcdef01234567 is not a commit",` +
				`"problems":[{"field":"evidence[0].ref","message":"no commit 0123456789ABCDEF0123456789abcdef01234567"}]}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{"Brain refused the evidence (evidence[0].ref)", "\n  evidence[0].ref\n"},
			[]string{"0123456789abcdef", "Brain says"},
		},
		{
			// BrainEmbeddings: the scanner names each field it refused.
			"quarantined",
			`{"code":"quarantined","detail":"Remove emails, phone numbers and credentials.","problems":[` +
				`{"field":"considered[0].evidence[0].ref","message":"looks like a phone number"}]}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{
				"Brain refused the capture request, and nothing was saved",
				"Brain says: Remove emails, phone numbers and credentials.",
				"  considered[0].evidence[0].ref: looks like a phone number",
			},
			nil,
		},
		{
			// A Brain before field names: its words alone.
			"quarantined, older Brain",
			`{"code":"quarantined","detail":"Remove emails, phone numbers and credentials."}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{"Brain refused the capture request, and nothing was saved\nBrain says: Remove emails"},
			nil,
		},
		{
			"evidence required",
			`{"code":"evidence_required","problems":[{"field":"considered[0].evidence"}]}`,
			http.StatusUnprocessableEntity, exit.Usage,
			[]string{"Brain needs evidence for this proposal (considered[0].evidence)", "nothing was saved"},
			nil,
		},
		{
			"rejected",
			`{"code":"rejected","detail":"SERVER-DETAIL","rejected":{"id":"` + rejectedID + `","by_role":"admin",` +
				`"at":"2026-12-20T15:04:05Z","reason":"Superseded by ADR 12\u001b[31m"}}`,
			http.StatusConflict, exit.Conflict,
			[]string{
				"Rejected by a workspace admin on 2026-12-20, saying: Superseded by ADR 12",
				"hep brain show " + rejectedID, "Nothing was saved", "new since the rejection",
				"ask an owner or admin to undo",
			},
			[]string{"SERVER-DETAIL", "\x1b"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var calls atomic.Int32

			env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				brainMemoryRequest(t, w, r, "capture")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})

			_, stderr := brainExecute(t, env, evidenceCapture, tc.code, "capture", "--stdin")
			if calls.Load() != 1 {
				t.Errorf("sent %d times", calls.Load())
			}

			for _, want := range tc.want {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr lacks %q: %s", want, stderr)
				}
			}

			for _, unwanted := range tc.unwanted {
				if strings.Contains(stderr, unwanted) {
					t.Errorf("stderr has %q: %s", unwanted, stderr)
				}
			}
		})
	}
}

// A comparison tells an agent that a person rejected an entry at the path,
// before it captures.
func TestBrainCompareShowsARejection(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		brainMemoryRequest(t, w, r, "compare")
		fmt.Fprint(w, `{"mode":"hybrid","comparison":"c1","items":[],"rejected":{"id":"`+searchID+`",`+
			`"path":"/projects/accounts/learnings/expiry.md","by_role":"owner","at":"2026-12-21T09:00:00Z",`+
			`"reason":"Not how we work."},"rejected_nearby":[{"id":"`+brainOperation+`",`+
			`"path":"/company/learnings/expiry.md","by_role":"admin","at":"2026-12-19T09:00:00Z",`+
			`"reason":"Too broad"}]}`)
	})

	draft := "{" + brainDraft + "}"

	out, _ := brainExecute(t, env, draft, exit.OK, "compare", "--stdin")
	for _, want := range []string{
		"Rejected /projects/accounts/learnings/expiry.md by a workspace owner on 2026-12-21, saying: Not how we work. ",
		"new since the rejection",
		"A rejected entry reads alike. Rejected /company/learnings/expiry.md by a workspace admin on 2026-12-19, " +
			"saying: Too broad.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("compare text lacks %q: %s", want, out)
		}
	}

	out, _ = brainExecute(t, env, draft, exit.OK, "compare", "--stdin", "--json")
	if !strings.Contains(out, `"rejected":{`) || !strings.Contains(out, `"by_role":"owner"`) ||
		!strings.Contains(out, `"rejected_nearby":[`) {
		t.Errorf("compare --json: %s", out)
	}
}

// Main: --json carries the refused fields with Brain's words, as refused
// imports do, never what was sent.
func TestBrainCaptureRefusalJSONNamesFieldsAndWhy(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		brainMemoryRequest(t, w, r, "capture")
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"quarantined","detail":"Remove phone numbers.","problems":[`+
			`{"field":"evidence[0].ref","message":"looks like a phone number"},`+
			`{"field":"evidence[1].supports","message":"looks like an email address"}]}`)
	})

	_, stderr := brainExecute(t, env, evidenceCapture, exit.Usage, "capture", "--stdin", "--json")

	var refusal struct {
		Error struct {
			Problem string `json:"problem"`
			Reason  string `json:"reason"`
			Fields  []struct {
				Path    string `json:"path"`
				Message string `json:"message"`
			} `json:"fields"`
		} `json:"error"`
	}

	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if sonic.UnmarshalString(lines[len(lines)-1], &refusal) != nil || refusal.Error.Problem != "quarantined" ||
		refusal.Error.Reason != "Remove phone numbers." || len(refusal.Error.Fields) != 2 ||
		refusal.Error.Fields[0].Path != "evidence[0].ref" ||
		refusal.Error.Fields[0].Message != "looks like a phone number" ||
		refusal.Error.Fields[1].Path != "evidence[1].supports" ||
		refusal.Error.Fields[1].Message != "looks like an email address" {
		t.Fatalf("--json refusal = %s", stderr)
	}
}

// ReviewCliSubs: Brain's words that quote a piece of what was sent, even
// inside the document, are left out; words naming an evidence type stay;
// commands in Brain's words are left as written; and Brain saying nothing
// was saved isn't said twice.
func TestBrainRefusalWordsNeverRepeatWhatWasSent(t *testing.T) {
	t.Parallel()

	answer := func(status int, body string) cli.Env {
		return brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
			brainMemoryRequest(t, w, r, "capture")
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		})
	}

	secret := strings.Replace(evidenceCapture, `"document":"private draft\n"`,
		`"document":"---\ntitle: *ghp_abcdef0123456789\n---\nprivate draft\n"`, 1)
	env := answer(http.StatusUnprocessableEntity, `{"code":"invalid_item",`+
		`"detail":"unknown anchor 'ghp_abcdef0123456789' referenced","problems":[{"field":"document",`+
		`"message":"line 2: token GHP_ABCDEF0123456789 is unknown"}]}`)

	if _, stderr := brainExecute(t, env, secret, exit.Usage, "capture", "--stdin"); strings.Contains(
		strings.ToLower(stderr), "ghp_") || !strings.Contains(stderr, "\n  document") {
		t.Errorf("a value inside the document = %s", stderr)
	}

	// A value sent with JSON escapes comes back decoded; an apostrophe opens no quote.
	escaped := strings.Replace(evidenceCapture, `"document":"private draft\n"`,
		`"document":"---\ntitle: *m\u00fcller7\u0040example.com\n---\nprivate draft\n"`, 1)
	env = answer(http.StatusUnprocessableEntity, `{"code":"invalid_item",`+
		`"detail":"Brain can't read the anchor 'm\u00fcller7@example.com' here"}`)

	if _, stderr := brainExecute(t, env, escaped, exit.Usage, "capture", "--stdin"); strings.Contains(stderr,
		"example.com") {
		t.Errorf("an escaped value = %s", stderr)
	}

	// A value Brain shortened is still a value (security review of #246).
	shortened := strings.Replace(evidenceCapture, `"document":"private draft\n"`,
		`"document":"---\ntitle: *correcthorsebatterystaple\n---\nprivate draft\n"`, 1)

	for _, detail := range []string{
		"unknown anchor 'correcthorse...' referenced", "unknown anchor “corr…aple”", "token correct... is unknown",
	} {
		env = answer(http.StatusUnprocessableEntity, `{"code":"invalid_item","detail":"`+detail+`"}`)
		if _, stderr := brainExecute(t, env, shortened, exit.Usage, "capture", "--stdin"); strings.Contains(stderr,
			"corr") {
			t.Errorf("a shortened value = %s", stderr)
		}
	}

	env = answer(http.StatusUnprocessableEntity, `{"code":"invalid_evidence","detail":"Run `+"`hep brain show x`"+
		`.","problems":[{"field":"evidence[0].ref","message":"use the full 40-character commit hash"}]}`)

	_, stderr := brainExecute(t, env, evidenceCapture, exit.Usage, "capture", "--stdin")
	if !strings.Contains(stderr, "evidence[0].ref: use the full 40-character commit hash") ||
		!strings.Contains(stderr, "Brain says: Run `hep brain show x`.") {
		t.Errorf("fixed words and Brain's commands = %s", stderr)
	}

	env = answer(http.StatusUnprocessableEntity, `{"code":"quarantined","detail":"Nothing was saved: `+
		`evidence[0].ref looks like a phone number."}`)
	if _, stderr = brainExecute(t, env, evidenceCapture, exit.Usage, "capture", "--stdin"); strings.Count(
		strings.ToLower(stderr), "nothing was saved") != 1 {
		t.Errorf("nothing was saved twice = %s", stderr)
	}
}
