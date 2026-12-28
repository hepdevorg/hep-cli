package cli_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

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

	const mandatory = "---\ntitle: Amounts\nenforcement: mandatory\n---\nUse minor units."

	env.EditBrain = func(_ context.Context, _, path string) error {
		return os.WriteFile(path, []byte(mandatory), 0o600)
	}

	out, _ := brainExecute(t, env, "", exit.Waiting, "edit", brainItemPath)
	if !strings.Contains(out, brainProposalID) || strings.Contains(out, "Saved Brain revision") ||
		strings.Contains(out, "HIDDEN") {
		t.Fatalf("edit reported a live write or leaked evidence: %s", out)
	}

	env.Terminal = nil
	out, _ = brainExecute(t, env, mandatory, exit.Waiting, "write", brainItemPath, "--if-match", `"4"`, "--json")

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

	out, _ := brainExecute(t, env, "", exit.OK, "scopes")
	if out != "/company (company)\n  /teams/payments (member)\n" {
		t.Fatalf("scope tree = %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "scopes", "/teams/payments")
	if !strings.Contains(out, "Revision: 2") {
		t.Fatalf("scope detail = %q", out)
	}

	brainExecute(t, env, "", exit.NotFound, "scopes", "/teams/hidden")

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
		if query.Get("action") != "delete" {
			t.Error("lost deletion filter")
		}

		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/waiting" && query.Get("pending") == "1" {
			fmt.Fprint(w, `{"items":[]}`)

			return
		}

		if r.URL.Path != "/v1/proposals" || query.Has("pending") {
			t.Errorf("unexpected request %s", r.URL)
		}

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

	brainExecute(t, env, "", exit.Usage, "waiting", "--all", "--action", "delete&cursor=x")

	out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--all", "--action", "delete")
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

func TestBrainRemovedReviewSurfacesCannotWrite(t *testing.T) {
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) {
		t.Error("obsolete review or console-only operation reached Brain")
	})

	for _, args := range [][]string{
		{"policy", "show"},
		{"policy", "set", "team", "update", "5"},
		{"proposals", "submit-group", "--stdin"},
		{"proposals", "revise-group", brainProposalID, "--stdin"},
		{"proposals", "approve", brainProposalID},
		{"proposals", "reject", brainProposalID},
		{"proposals", "request-changes", brainProposalID, "--stdin"},
		{"api", "GET", "/v1/approval-policy"},
		{"api", "PUT", "/v1/approval-policy", "--stdin"},
		{"api", "POST", "/v1/proposals/groups", "--stdin"},
		{"api", "PUT", brainProposalRoute + "/group", "--stdin"},
		{"api", "POST", brainProposalRoute + ":approve"},
		{"api", "POST", brainProposalRoute + ":reject"},
		{"api", "POST", brainProposalRoute + ":request-changes", "--stdin"},
		{"api", "POST", "/v1/suspend", "--stdin"},
		{"api", "POST", "/v1/withdraw", "--stdin"},
		{"api", "POST", "/v1/restore", "--stdin"},
	} {
		brainExecute(t, env, brainProposalGroup, exit.Usage, args...)
	}
}

func TestBrainProposalGroupReview(t *testing.T) {
	const summary = `{"id":"` + brainProposalID + `","action":"update","title":"Combine guides",
		"state":"pending","group_size":2,"approvals":0,"required":1}`

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/waiting":
			fmt.Fprint(w, `{"items":[]}`)
		case "GET /v1/proposals":
			fmt.Fprint(w, `{"proposals":[`+summary+`]}`)
		case "GET " + brainProposalRoute:
			fmt.Fprint(w, strings.TrimSuffix(summary, "}")+`,"group_stale":true,"can_approve":false,
				"evidence":{"origin":"human","group":`+brainProposalGroup+`}}`)
		default:
			t.Error("unexpected group review operation")
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--all")
	if !strings.Contains(out, "group (2 changes)") || !strings.Contains(out, "Combine guides") {
		t.Fatalf("list hid group size or title: %q", out)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "waiting", brainProposalID)
	for _, value := range []string{`"group_stale":true`, `"can_approve":false`, "Private draft", brainItemID} {
		if !strings.Contains(out, value) {
			t.Fatalf("show lost group evidence or review state: %q", out)
		}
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

		if r.URL.Path != brainProposalRoute+":comment" {
			t.Error("unexpected proposal operation")
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":%q,"state":"pending","reviews":[{"comment":%q}]}`, brainProposalID, feedback)
	})

	out, stderr := brainExecute(t, env, " "+feedback+"\n", exit.OK, "proposals", "comment", brainProposalID, "--stdin")
	if !strings.Contains(out, "pending") || strings.Contains(out+stderr, "units") {
		t.Error("incorrect comment receipt or echoed feedback")
	}

	out, stderr = brainExecute(t, env, feedback, exit.OK, "proposals", "comment", brainProposalID, "--stdin", "--json")
	if !strings.Contains(out, brainProposalID) || strings.Contains(out+stderr, "units") {
		t.Error("JSON receipt missing or leaked feedback")
	}

	brainExecute(t, env, "", exit.Usage, "proposals", "comment", brainProposalID)

	for _, input := range []string{" \t", strings.Repeat("é", 4097), "\xff"} {
		brainExecute(t, env, input, exit.Usage, "proposals", "comment", brainProposalID, "--stdin")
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
		case "GET /v1/waiting":
			fmt.Fprint(w, `{"items":[]}`)
		case "GET /v1/proposals":
			fmt.Fprint(w, `{"proposals":[`+proposal+`]}`)
		case "GET " + brainProposalRoute:
			fmt.Fprint(w, proposal)
		case "POST " + brainProposalRoute + ":withdraw":
			fmt.Fprint(w, strings.Replace(proposal, `"pending"`, `"withdrawn"`, 1))
		case "POST " + "/v1/proposals/" + brainItemID + ":withdraw":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprintf(w, `{"code":"invalid_proposal_state","detail":%q}`, secret)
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

	out, _ := brainExecute(t, env, "", exit.OK, "waiting", "--all")
	if !strings.Contains(out, "pending") || !strings.Contains(out, brainProposalID) {
		t.Fatalf("proposal list = %q", out)
	}

	brainExecute(t, env, "", exit.OK, "waiting", brainProposalID)

	out, _ = brainExecute(t, env, "", exit.OK, "proposals", "withdraw", brainProposalID)
	if !strings.Contains(out, "withdrawn") {
		t.Fatalf("withdrawal did not report the new state: %q", out)
	}

	out, stderr := brainExecute(t, env, "", exit.Conflict, "proposals", "withdraw", brainItemID)
	if out != "" || !strings.Contains(stderr, "current state") || strings.Contains(stderr, secret) {
		t.Fatalf("unsanitized or misclassified proposal error: %q %q", out, stderr)
	}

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

	brainExecute(t, env, `{"workspace_id":"foreign"}`, exit.Usage, "api", "POST", "/v1/capture", "--stdin")
	brainExecute(t, env, "{}", exit.Usage, "api", "POST", "/v1/projects/accounts/render-credentials", "--stdin")
	// Dreaming is in the Brain console only (ADR 0011).
	brainExecute(t, env, `{"scope":"/company"}`, exit.Usage, "api", "POST", "/v1/dream-run", "--stdin")
	brainExecute(t, env, "", exit.Usage, "api", "GET", "/v1/resolve?repository=123")
}

// Main's QA check: a path outside every scope, which no entry has, said
// "provide a supported Brain API method and /v1 path" from show and a vague
// refusal from show --raw. It is refused before Brain, saying how a path starts.
func TestBrainPathOutsideEveryScope(t *testing.T) {
	t.Parallel()

	env := brainFixture(
		t,
		func(http.ResponseWriter, *http.Request) { t.Error("a path outside every scope reached Brain") },
	)

	for _, args := range [][]string{
		{"show", "/nope.md"}, {"show", "/nope.md", "--raw"}, {"ls", "/nope/"}, {"write", "/nope.md"},
	} {
		if _, stderr := brainExecute(t, env, "x", exit.Usage, args...); !strings.Contains(stderr,
			"a Brain path starts with its scope") {
			t.Errorf("%v = %s", args, stderr)
		}
	}
}
