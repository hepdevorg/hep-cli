package cli_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainItemID        = "018dd575-3a7e-7020-8922-8623cec9c1fa"
	brainProposalID    = "018dd575-3a7e-7020-8922-8623cec9c1fb"
	brainItemPath      = "/teams/payments/learnings/amounts.md"
	brainItemRoute     = "/v1/items/" + brainItemID
	brainProposalRoute = "/v1/proposals/" + brainProposalID
)

func TestBrainProposalWriteAndEdit(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vault"+brainItemPath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}

		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/markdown")
			w.Header().Set("ETag", `"4"`)
			fmt.Fprint(w, "old")

			return
		}

		if r.Method != http.MethodPut || r.Header.Get("If-Match") != `"4"` {
			t.Error("proposal submission did not preserve its expected revision")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(
			w,
			`{"id":%q,"state":"pending","expected_revision":4,"evidence":{"body":"HIDDEN"}}`,
			brainProposalID,
		)
	})
	env.Source["EDITOR"] = "fixture"
	env.Terminal = func(any) bool { return true }
	env.EditBrain = func(_ context.Context, _, path string) error { return os.WriteFile(path, []byte("new"), 0o600) }

	out, _ := brainExecute(t, env, "", exit.Waiting, "edit", brainItemPath)
	if !strings.Contains(out, brainProposalID) || strings.Contains(out, "Saved Brain revision") ||
		strings.Contains(out, "HIDDEN") {
		t.Fatalf("edit reported a live write or leaked evidence: %s", out)
	}

	env.Terminal = nil
	out, _ = brainExecute(t, env, "draft", exit.Waiting, "write", brainItemPath, "--if-match", `"4"`, "--json")

	var proposal map[string]any
	if err := sonic.Unmarshal([]byte(out), &proposal); err != nil || proposal["proposal_id"] != brainProposalID ||
		proposal["state"] != "pending" || proposal["revision"] != nil || strings.Contains(out, "HIDDEN") {
		t.Fatalf("write receipt = %s", out)
	}
}

func TestBrainCategoryList(t *testing.T) {
	const cursor = "a+/=&?"

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/categories" ||
			r.Header.Get("Accept") != "application/json" {
			t.Error("expected a category page as JSON")
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Query().Get("cursor") {
		case "":
			fmt.Fprintf(w, `{"categories":["Code review","Engineering"],"next_cursor":%q}`, cursor)
		case cursor:
			fmt.Fprint(w, `{"categories":["R&D / café","engineering"]}`)
		default:
			t.Error("category cursor did not round-trip")
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "category", "list")
	if out != "Code review\nEngineering\nR&D / café\nengineering\n" {
		t.Fatalf("category list = %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "category", "list", "--json")
	if strings.TrimSpace(out) != `{"categories":["Code review","Engineering","R&D / café","engineering"]}` {
		t.Fatalf("category JSON = %q", out)
	}

	brainExecute(t, env, "", exit.Usage, "category", "list", "Engineering")
}

func TestBrainCategoryListOutput(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"categories":["one\nline\u001b[2J\u202e"]}`)
	})

	out, _ := brainExecute(t, env, "", exit.OK, "category", "list")
	if out != `one\nline\x1b[2J\u202e`+"\n" {
		t.Fatalf("unsafe terminal category = %q", out)
	}

	empty := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"categories":[]}`)
	})

	out, _ = brainExecute(t, empty, "", exit.OK, "category", "list", "--json")
	if strings.TrimSpace(out) != `{"categories":[]}` {
		t.Fatalf("empty category JSON = %q", out)
	}
}

func TestBrainCategoryListRefusesCursorCycle(t *testing.T) {
	var requests atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) > 3 {
			t.Error("continued after a repeated cursor")
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Query().Get("cursor") {
		case "":
			fmt.Fprint(w, `{"categories":["A"],"next_cursor":"first"}`)
		case "first":
			fmt.Fprint(w, `{"categories":["B"],"next_cursor":"second"}`)
		case "second":
			fmt.Fprint(w, `{"categories":["C"],"next_cursor":"first"}`)
		}
	})

	out, _ := brainExecute(t, env, "", exit.Failure, "category", "list", "--json")
	if out != "" {
		t.Fatalf("printed a partial category list: %q", out)
	}
}

func TestBrainManagementScopeAndItem(t *testing.T) {
	const cursor = "a+/?="

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/json" {
			t.Error("management reads must negotiate JSON")
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/scopes":
			switch r.URL.Query().Get("cursor") {
			case "":
				fmt.Fprintf(
					w,
					`{"scopes":[{"id":"company","path":"/company","kind":"company","revision":1,"via":"company"}],"next_cursor":%q}`,
					cursor,
				)
			case cursor:
				fmt.Fprint(
					w,
					`{"scopes":[{"id":"team","parent_id":"company","path":"/teams/payments","kind":"team","revision":2,"via":"member"}]}`,
				)
			default:
				t.Error("scope cursor did not round-trip")
			}
		case "/v1/vault" + brainItemPath, brainItemRoute:
			w.Header().Set("ETag", `"4"`)
			fmt.Fprintf(
				w,
				`{"id":%q,"path":%q,"title":"Amounts","state":"accepted","revision":4,"rendered_body":"Use minor units."}`,
				brainItemID,
				brainItemPath,
			)
		case brainItemRoute + "/revisions":
			fmt.Fprintf(
				w,
				`{"revisions":[{"revision":3,"path":%q,"title":"Amounts v3","state":"accepted"}]}`,
				brainItemPath,
			)
		case brainItemRoute + "/revisions/3":
			w.Header().Set("ETag", `"3"`)
			fmt.Fprintf(
				w,
				`{"id":%q,"path":%q,"title":"Amounts v3","state":"accepted","revision":3}`,
				brainItemID,
				brainItemPath,
			)
		case brainItemRoute + "/backlinks":
			fmt.Fprint(
				w,
				`{"backlinks":[{"path":"/teams/payments/learnings/ledger.md","title":"Ledger","state":"accepted"}]}`,
			)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "scope", "tree")
	if out != "/company (company)\n  /teams/payments (member)\n" {
		t.Fatalf("scope tree = %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "scope", "show", "/teams/payments")
	if !strings.Contains(out, "Revision: 2") {
		t.Fatalf("scope detail = %q", out)
	}

	brainExecute(t, env, "", exit.NotFound, "scope", "show", "/teams/hidden")

	out, _ = brainExecute(t, env, "", exit.OK, "show", brainItemPath, "--revisions", "--backlinks", "--json")

	var item struct {
		ETag      string                   `json:"etag"`
		Revisions []struct{ Revision int } `json:"revisions"`
		Backlinks []struct{ Title string } `json:"backlinks"`
	}
	if err := sonic.Unmarshal([]byte(out), &item); err != nil || item.ETag != `"4"` ||
		len(item.Revisions) != 1 || item.Revisions[0].Revision != 3 ||
		len(item.Backlinks) != 1 || item.Backlinks[0].Title != "Ledger" {
		t.Fatalf("item detail = %s", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "show", brainItemID, "--revision", "3")
	if !strings.Contains(out, `Revision: 3 (ETag: "3")`) {
		t.Fatalf("historical revision = %q", out)
	}
}

func TestBrainProposalFilteredPages(t *testing.T) {
	const cursor = "a+/=&?"

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/v1/proposals" || query.Get("action") != "delete" {
			t.Error("lost deletion filter")
		}

		w.Header().Set("Content-Type", "application/json")

		switch query.Get("cursor") {
		case "":
			fmt.Fprintf(w, `{"proposals":[{"id":%q,"state":"pending","action":"delete","title":"Old guide",
				"changes_requested":2}],"next_cursor":%q}`, brainProposalID, cursor)
		case cursor:
			fmt.Fprintf(w, `{"proposals":[{"id":%q,"state":"pending","action":"delete",
				"path":"/team/old-notes.md"}]}`, brainItemID)
		default:
			t.Error("wrong cursor")
		}
	})

	brainExecute(t, env, "", exit.Usage, "proposals", "list", "--action", "delete&cursor=x")

	out, _ := brainExecute(t, env, "", exit.OK, "proposals", "list", "--action", "delete")
	if !strings.Contains(out, "Old guide") || !strings.Contains(out, "2 changes requested") ||
		!strings.Contains(out, "old-notes.md") {
		t.Fatalf("missing proposal details: %q", out)
	}
}

const brainProposalGroup = `{"title":"Combine guides","changes":[
	{"path":"/company/learnings/guide.md","action":"update","expected_revision":4,
	"reason":"Fold in the notes","document":"---\ntitle: Guide\n---\nPrivate draft\n"},
	{"path":"/company/learnings/notes.md","action":"delete","expected_revision":3,
	"reason":"Now in the guide"}],"sources":[{"id":"` + brainItemID + `","revision":3}]}`

func TestBrainProposalGroupSubmission(t *testing.T) {
	const (
		revisedID = "018dd575-3a7e-7020-8922-8623cec9c1fc"
		revised   = `{"title":"Combine guides","changes":[
		{"path":"/company/learnings/guide.md","action":"update","expected_revision":4,
		"reason":"Include feedback","document":"---\ntitle: Guide\n---\nPrivate revision\n"},
		{"path":"/company/learnings/notes.md","action":"delete","expected_revision":3,
		"reason":"Now in the guide"}]}`
	)

	f := newFixture(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.issuer.validAccess(r.Header.Get("Authorization"), brainAudience) ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Error("expected a signed-in Brain JSON request")
		}

		var id, want string

		switch r.Method + " " + r.URL.RequestURI() {
		case "POST /v1/proposals/groups":
			id, want = brainProposalID, brainProposalGroup
		case "PUT " + brainProposalRoute + "/group":
			id, want = revisedID, revised
		default:
			t.Error("unexpected group write")
			w.WriteHeader(http.StatusNotFound)

			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != want {
			t.Error("changed the submitted documents, reasons or sources")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"id":%q,"action":"update","state":"pending","group_size":2,
			"title":"Combine guides","evidence":{"group":%s}}`, id, want)
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.mustRun("", "--qa", "login")

	out := f.mustRun(brainProposalGroup, "--qa", "brain", "proposals", "submit-group", "--stdin")
	if !strings.Contains(out, brainProposalID) || !strings.Contains(out, "pending") ||
		strings.Contains(out, "Private") {
		t.Fatalf("group submission receipt = %q", out)
	}

	out = f.mustRun(revised, "--qa", "brain", "proposals", "revise-group", brainProposalID, "--stdin", "--json")
	if !strings.Contains(out, revisedID) || !strings.Contains(out, `"group_size":2`) ||
		strings.Contains(out, "Private") {
		t.Fatalf("expected a new review without evidence in the receipt: %q", out)
	}
}

func TestBrainReviseGeneratedSuggestion(t *testing.T) {
	const single = `{"title":"Clarify retry guidance","changes":[{"path":"/company/learnings/payment.md","action":"update","expected_revision":1,"reason":"Clarify","document":"Check first."}]}`

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != brainProposalRoute+"/group" {
			t.Error("single-entry revision must replace its existing review")
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"id":%q,"state":"pending","group_size":1}`, brainProposalID)
	})

	brainExecute(t, env, single, exit.Usage, "proposals", "submit-group", "--stdin")

	out, _ := brainExecute(t, env, single, exit.OK, "proposals", "revise-group", brainProposalID, "--stdin")
	if !strings.Contains(out, "group (1 change)") {
		t.Fatalf("missing group review indicator: %q", out)
	}
}

func TestBrainProposalGroupInput(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) {
		t.Error("invalid group reached Brain")
	})

	brainExecute(t, env, brainProposalGroup, exit.Usage, "proposals", "submit-group")
	brainExecute(t, env, brainProposalGroup, exit.Usage, "proposals", "revise-group", brainProposalID)
	brainExecute(t, env, brainProposalGroup, exit.Usage, "proposals", "revise-group", "../other", "--stdin")
	brainExecute(t, env, "", exit.Usage, "proposals", "reject", brainProposalID, "--group")

	for _, input := range []string{
		"", "[]", brainProposalGroup + "{}", strings.Repeat(" ", 1<<20) + brainProposalGroup,
		`{"title":"Private","changes":[]}`,
		strings.Replace(brainProposalGroup, `"title"`, `"workspace":"other","title"`, 1),
		strings.Replace(brainProposalGroup, `"update"`, `"create"`, 1),
		strings.Replace(brainProposalGroup, `"delete"`, `"update"`, 1),
		strings.Replace(brainProposalGroup, `"/company/`, `"/projects/guide/`, 1),
		strings.Replace(brainProposalGroup, `"revision":3`, `"revision":0`, 1),
		strings.Replace(brainProposalGroup, "Private", "\xff", 1),
	} {
		out, stderr := brainExecute(t, env, input, exit.Usage, "proposals", "submit-group", "--stdin")
		if out != "" || strings.Contains(stderr, "Private") {
			t.Error("invalid input echoed document content")
		}
	}

	env.Terminal = func(any) bool { return true }
	brainExecute(t, env, brainProposalGroup, exit.Usage, "proposals", "submit-group", "--stdin")
}

func TestBrainProposalGroupRequiresPerson(t *testing.T) {
	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"code":"person_token_required","detail":"Private detail"}`)
	})

	input := strings.ReplaceAll(brainProposalGroup, "/company/", "/projects/payments/")
	input = strings.Replace(input, `"update","expected_revision":4`, `"create","expected_revision":0`, 1)

	out, stderr := brainExecute(t, env, input, exit.Auth, "proposals", "submit-group", "--stdin")
	if out != "" || !strings.Contains(stderr, "without a scoped key") || strings.Contains(stderr, "Private") {
		t.Fatalf("missing sign-in advice or leaked content: %q %q", out, stderr)
	}
}

func TestBrainProposalGroupReview(t *testing.T) {
	const (
		summary = `{"id":"` + brainProposalID + `","action":"update","title":"Combine guides",
		"state":"pending","group_size":2,"approvals":0,"required":1}`
		feedback = `checked "links"`
	)

	var votes atomic.Int32

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/proposals":
			fmt.Fprint(w, `{"proposals":[`+summary+`]}`)
		case "GET " + brainProposalRoute:
			fmt.Fprint(w, strings.TrimSuffix(summary, "}")+`,"group_stale":true,"can_approve":false,
				"evidence":{"origin":"human","group":`+brainProposalGroup+`}}`)
		case "POST " + brainProposalRoute + ":approve":
			switch votes.Add(1) {
			case 1:
				if r.ContentLength != 0 {
					t.Error("implicitly opted into group approval")
				}

				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"code":"group_review_required","detail":"Private"}`)

				return
			case 2, 3:
				var body map[string]string
				if r.Header.Get("Content-Type") != "application/json" ||
					sonic.ConfigDefault.NewDecoder(r.Body).
						Decode(&body) !=
						nil || body["group_id"] != brainProposalID ||
					(votes.Load() == 2 && len(body) != 1) || (votes.Load() == 3 && body["comment"] != feedback) {
					t.Error("approval did not bind the group ID and optional feedback")
				}
			default:
				t.Error("unexpected extra vote")
			}

			fmt.Fprint(w, summary)
		default:
			t.Error("unexpected group review operation")
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "proposals", "list")
	if !strings.Contains(out, "group (2 changes)") || !strings.Contains(out, "Combine guides") {
		t.Fatalf("list hid group size or title: %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "proposals", "show", brainProposalID)
	for _, value := range []string{`"group_stale":true`, `"can_approve":false`, "Private draft", brainItemID} {
		if !strings.Contains(out, value) {
			t.Fatalf("show lost group evidence or review state: %q", out)
		}
	}

	out, stderr := brainExecute(t, env, "", exit.Conflict, "proposals", "approve", brainProposalID)
	if out != "" || !strings.Contains(stderr, "--group") || strings.Contains(stderr, "Private") || votes.Load() != 1 {
		t.Fatalf("missing safe opt-in instructions: %q %q", out, stderr)
	}

	brainExecute(t, env, "", exit.OK, "proposals", "approve", brainProposalID, "--group")

	out, stderr = brainExecute(
		t,
		env,
		feedback+"\n",
		exit.OK,
		"proposals",
		"approve",
		brainProposalID,
		"--group",
		"--stdin",
	)
	if votes.Load() != 3 || strings.Contains(out+stderr, "links") {
		t.Error("missing vote or echoed approval comment")
	}
}

func TestBrainProposalFeedback(t *testing.T) {
	const feedback = `check "units"`

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" ||
			sonic.ConfigDefault.NewDecoder(r.Body).Decode(&body) != nil || body["comment"] != feedback {
			t.Error("expected trimmed JSON feedback")
		}

		approvals, requests := 0, 0

		switch r.URL.Path {
		case brainProposalRoute + ":request-changes":
			requests = 1
		case brainProposalRoute + ":approve":
			approvals = 1
		case brainProposalRoute + ":comment", brainProposalRoute + ":reject":
		default:
			t.Error("unexpected proposal operation")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"state":"pending","approvals":%d,"required":2,
			"changes_requested":%d,"reviews":[{"comment":%q}]}`, brainProposalID, approvals, requests, feedback)
	})

	for _, tc := range []struct{ action, votes string }{
		{"comment", "0/2 approvals, 0 changes requested"},
		{"request-changes", "0/2 approvals, 1 change requested"},
		{"approve", "1/2 approvals, 0 changes requested"},
		{"reject", "0/2 approvals"},
	} {
		out, stderr := brainExecute(
			t,
			env,
			" "+feedback+"\n",
			exit.OK,
			"proposals",
			tc.action,
			brainProposalID,
			"--stdin",
		)
		if !strings.Contains(out, tc.votes) || strings.Contains(out+stderr, "units") {
			t.Errorf("%s: wrong vote totals or echoed feedback", tc.action)
		}
	}

	out, stderr := brainExecute(t, env, feedback, exit.OK, "proposals", "comment", brainProposalID, "--stdin", "--json")
	if !strings.Contains(out, brainProposalID) || strings.Contains(out+stderr, "units") {
		t.Error("JSON receipt missing or leaked feedback")
	}

	brainExecute(t, env, "", exit.Usage, "proposals", "comment", brainProposalID)
	brainExecute(t, env, "", exit.Usage, "api", "POST", brainProposalRoute+":request-changes")
	brainExecute(
		t,
		env,
		`{"comment":"check \"units\""}`,
		exit.OK,
		"api",
		"POST",
		brainProposalRoute+":approve",
		"--stdin",
	)

	for _, input := range []string{" \t", strings.Repeat("é", 4097), "\xff"} {
		brainExecute(t, env, input, exit.Usage, "proposals", "request-changes", brainProposalID, "--stdin")
	}

	env.Terminal = func(any) bool { return true }
	brainExecute(t, env, feedback, exit.Usage, "proposals", "comment", brainProposalID, "--stdin")
}

func TestBrainManagementProposalsPolicyAndAPI(t *testing.T) {
	const secret = "foreign workspace document"

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		proposal := fmt.Sprintf(
			`{"id":%q,"action":"update","state":"pending","approvals":1,"required":2}`,
			brainProposalID,
		)

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/proposals":
			fmt.Fprint(w, `{"proposals":[`+proposal+`]}`)
		case "GET " + brainProposalRoute, "POST " + brainProposalRoute + ":approve":
			fmt.Fprint(w, proposal)
		case "POST " + brainProposalRoute + ":reject", "POST " + brainProposalRoute + ":withdraw":
			state := "rejected"
			if strings.HasSuffix(r.URL.Path, ":withdraw") {
				state = "withdrawn"
			}

			fmt.Fprint(w, strings.Replace(proposal, `"pending"`, strconv.Quote(state), 1))
		case "POST " + "/v1/proposals/" + brainItemID + ":reject":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, `{"code":"invalid_proposal_state","detail":%q}`, secret)
		case "GET /v1/approval-policy":
			fmt.Fprint(w, `[{"level":"team","create":1,"update":2,"delete":3}]`)
		case "PUT /v1/approval-policy":
			var input map[string]any

			err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&input)
			if err != nil || r.Header.Get("Content-Type") != "application/json" {
				t.Error("invalid policy request content")
			}

			if input["level"] == "team" {
				if input["create"] != float64(1) || input["update"] != float64(5) || input["delete"] != float64(3) {
					t.Errorf("lost unrelated counts: %v", input)
				}
			} else if input["scope"] != "/teams/payments" || input["create"] != nil || input["update"] != float64(2) || input["delete"] != nil {
				t.Errorf("wrong scope overrides: %v", input)
			}

			w.WriteHeader(http.StatusNoContent)
		case "GET /v1/workspace":
			fmt.Fprint(w, `{"id":"visible-workspace"}`)
		case "GET " + brainItemRoute:
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"code":"not_found","detail":%q}`, secret)
		default:
			t.Errorf("unexpected route %s %s", r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "proposals", "list")
	if !strings.Contains(out, "1/2 approvals") || !strings.Contains(out, brainProposalID) {
		t.Fatalf("proposal list = %q", out)
	}

	brainExecute(t, env, "", exit.OK, "proposals", "show", brainProposalID)

	out, _ = brainExecute(t, env, "", exit.OK, "proposals", "approve", brainProposalID)
	if !strings.Contains(out, "pending") {
		t.Fatalf("one vote was not shown as still pending: %q", out)
	}

	for action, state := range map[string]string{"reject": "rejected", "withdraw": "withdrawn"} {
		out, _ = brainExecute(t, env, "", exit.OK, "proposals", action, brainProposalID)
		if !strings.Contains(out, state) {
			t.Fatalf("%s did not report %s: %q", action, state, out)
		}
	}

	out, stderr := brainExecute(t, env, "", exit.Conflict, "proposals", "reject", brainItemID)
	if out != "" || !strings.Contains(stderr, "current state") || strings.Contains(stderr, secret) {
		t.Fatalf("unsanitized or misclassified proposal error: %q %q", out, stderr)
	}

	brainExecute(t, env, "", exit.OK, "policy", "show")
	brainExecute(t, env, "", exit.OK, "policy", "set", "team", "update", "5")
	brainExecute(t, env, "", exit.Usage, "policy", "set", "repository", "update", "5")
	brainExecute(t, env, "", exit.OK, "policy", "set", "/teams/payments", "inherit", "2", "inherit")

	out, _ = brainExecute(t, env, "", exit.OK, "api", "GET", "/v1/workspace")
	if !strings.Contains(out, "visible-workspace") {
		t.Fatalf("API workspace = %q", out)
	}

	out, stderr = brainExecute(t, env, "", exit.NotFound, "api", "GET", brainItemRoute)
	if out != "" || strings.Contains(stderr, secret) {
		t.Fatalf("API printed hidden error content: %q %q", out, stderr)
	}

	for _, path := range []string{
		"https://example.com/v1/workspace", "//example.com/v1/workspace", "/v1/unknown",
		"/v1/workspace?access_token=exfiltrate", "/v1/workspace?workspace_id=foreign", "/v1/vault/me/../workspace",
		"/v1/vault/me/%2e%2e/workspace", "/v1/workspace#fragment",
	} {
		brainExecute(t, env, "", exit.Usage, "api", "GET", path)
	}

	brainExecute(t, env, `{"workspace_id":"foreign"}`, exit.Usage, "api", "PUT", "/v1/approval-policy", "--stdin")
	brainExecute(t, env, "{}", exit.Usage, "api", "POST", "/v1/projects/accounts/render-credentials", "--stdin")
	brainExecute(t, env, "", exit.Usage, "api", "GET", "/v1/resolve?repository=123")
}
