package cli_test

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/puzpuzpuz/xsync/v4"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	flowsWorkflowID = "0b7c6d0e-1f2a-4b3c-8d4e-5f6a7b8c9d0e"
	flowsDraft      = "document:\n  name: triage-inbox\ndo:\n  - fetch:\n      call: mcp\n"
)

// flowsKey holds every Flows grant; flowsReadKey only flows.read, so the
// fake refuses its writes with grant_required.
var (
	flowsKey     = "hep_" + strings.Repeat("f", 88)
	flowsReadKey = "hep_" + strings.Repeat("r", 88)
)

// fakeFlows is a Flows API serving one Workflow, triage-inbox: its draft
// (revision and source), validation that refuses the secret ONCALL_TKN,
// promotion that needs a passing test of the version, and a test run that
// finishes on its second read.
type fakeFlows struct {
	*httptest.Server
	revision atomic.Int64
	source   atomic.Pointer[string]
	// tested is the version whose test passed (0: none).
	tested atomic.Int64
	reads  atomic.Int64
	// fail makes test runs fail.
	fail atomic.Bool
	// paused is whether the schedule weekdayMorning is paused.
	paused atomic.Bool
	// listFails makes listing triggers fail.
	listFails atomic.Bool
	// budgets are the workflow's token budgets; nil is a server from before them.
	budgets atomic.Pointer[map[string]*int64]
	// patches counts the workflow updates sent.
	patches atomic.Int64
	// refuse is the 422 code that starting a run answers; empty starts it.
	refuse atomic.Pointer[string]
	// reused makes starting a run answer the finished one of a dedupe key.
	reused atomic.Bool
	// slug names the workflow; nil is triage-inbox.
	slug atomic.Pointer[string]
	// budgetSpent makes a failing run fail with budget_exceeded.
	budgetSpent atomic.Bool
	// auths are the Authorization headers seen; secrets the values set.
	auths   *xsync.Map[string, struct{}]
	secrets *xsync.Map[string, string]
}

func newFlowsFixture(t *testing.T) (*fixture, *fakeFlows) {
	t.Helper()

	f := newFixture(t)
	fake := &fakeFlows{auths: xsync.NewMap[string, struct{}](), secrets: xsync.NewMap[string, string]()}
	fake.revision.Store(23)

	source := flowsDraft
	fake.source.Store(&source)
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		fake.auths.Store(auth, struct{}{})

		if auth != "Bearer "+flowsKey && auth != "Bearer "+flowsReadKey && !f.issuer.validAccess(auth, flowsAudience) {
			flowsProblem(t, w, http.StatusUnauthorized, "unauthenticated", "")

			return
		}

		if auth == "Bearer "+flowsReadKey && r.Method != http.MethodGet {
			// A grant outside the catalog is never repeated.
			grant := "flows.made_up"
			if strings.HasPrefix(r.URL.Path, "/v1/secrets/") {
				grant = "flows.write_secrets"
			}

			flowsProblem(t, w, http.StatusForbidden, "grant_required", `,"grant":"`+grant+`"`)

			return
		}

		fake.serve(t, w, r)
	}))
	t.Cleanup(fake.Close)
	f.flowsURL = fake.URL

	if err := os.MkdirAll(f.path("project"), 0o700); err != nil {
		t.Fatal(err)
	}

	return f, fake
}

func flowsProblem(t *testing.T, w http.ResponseWriter, status int, code, extra string) {
	t.Helper()

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)

	if _, err := io.WriteString(w, `{"status":`+itoa(status)+`,"code":"`+code+`","title":"x","detail":"server detail"`+
		extra+`}`); err != nil {
		t.Error(err)
	}
}

func itoa(n int) string {
	body, _ := sonic.Marshal(n) //nolint:errcheck // an int always marshals.

	return string(body)
}

func flowsJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()

	body, err := sonic.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	w.Header().Set("Content-Type", "application/json")

	if _, err = w.Write(body); err != nil {
		t.Error(err)
	}
}

const flowsBase = "/v1/workflows/" + flowsWorkflowID

func (fake *fakeFlows) workflow() map[string]any {
	workflow := map[string]any{
		"id": flowsWorkflowID, "name": "Triage inbox", "slug": "triage-inbox", "owner_user_id": issuerSubject,
		"state": "active", "active_version_number": 4, "auto_rollback": map[string]any{"enabled": true, "after": 3},
		"created_at": "2026-11-01T00:00:00Z", "updated_at": "2026-11-01T00:00:00Z",
	}
	if slug := fake.slug.Load(); slug != nil {
		workflow["slug"] = *slug
	}

	if budgets := fake.budgets.Load(); budgets != nil {
		workflow["token_budgets"] = *budgets
	}

	return workflow
}

// schedule is the trigger weekdayMorning, on or paused.
func (fake *fakeFlows) schedule() map[string]any {
	state, next := "on", any("2026-11-30T09:00:00Z")
	if fake.paused.Load() {
		state, next = "paused", nil
	}

	return map[string]any{
		"name": "weekdayMorning", "kind": "schedule", "state": state, "enabled": state == "on",
		"schedule": map[string]any{"cron": "0 9 * * 1-5", "timezone": "Europe/Lisbon", "next_fire_at": next},
	}
}

func (fake *fakeFlows) draft() map[string]any {
	return map[string]any{
		"workflow_id": flowsWorkflowID, "source": *fake.source.Load(), "revision": fake.revision.Load(),
		"valid": true, "problems": []any{}, "updated_at": "2026-11-29T00:00:00Z",
	}
}

func (fake *fakeFlows) problems(source string) []map[string]any {
	if !strings.Contains(source, "ONCALL_TKN") {
		return nil
	}

	return []map[string]any{
		{
			"path":     "/do/4/pageOnCall/with/headers/authorization",
			"line":     83,
			"column":   24,
			"severity": "error",
			"code":     "secret_unknown",
			"message":  `Unknown secret "ONCALL_TKN". Add it in Settings → Secrets, or fix the name.`,
		},
	}
}

func (fake *fakeFlows) run(status string, steps int) map[string]any {
	run := map[string]any{
		"id": "run_t7k2p9", "workflow_id": flowsWorkflowID, "kind": "test", "status": status, "version_number": 6,
		"trigger": "test", "active_ms": 7104, "step_count": steps, "created_at": "2026-11-29T09:00:00Z",
	}
	journal := []map[string]any{}

	for i := range steps {
		journal = append(journal, map[string]any{
			"seq": i + 1, "path": "/do/" + itoa(i), "attempt": 1, "task": []string{"fetchIssues", "classify"}[i],
			"kind": []string{"mcp", "llm"}[i], "status": "succeeded", "duration_ms": 800,
			"started_at": "2026-11-29T09:00:00Z", "finished_at": "2026-11-29T09:00:01Z",
		})
	}

	if status == "failed" {
		run["error"] = map[string]any{"code": "step_failed", "title": "A step failed"}

		if fake.budgetSpent.Load() {
			run["error"] = map[string]any{
				"code":  "budget_exceeded",
				"title": "budget_exceeded: This workflow's daily token budget is spent: 1,002 of 1,000 tokens today (UTC).",
			}
		}
	}

	run["steps"] = journal

	return run
}

func (fake *fakeFlows) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()

	var body struct {
		Source         string  `json:"source"`
		Value          string  `json:"value"`
		OverrideReason *string `json:"override_reason"`
		IfRevision     int64   `json:"if_revision"`
		Version        int64   `json:"version"`
		// TokenBudgets holds only the members the request names.
		TokenBudgets map[string]*int64 `json:"token_budgets"`
	}

	if raw, err := io.ReadAll(r.Body); err != nil || (len(raw) != 0 && sonic.Unmarshal(raw, &body) != nil) {
		t.Error("an unreadable request body")
	}

	switch r.Method + " " + r.URL.Path {
	case "GET /v1/workflows":
		if r.URL.Query().Get("state") == "archived" {
			archived := fake.workflow()
			archived["slug"], archived["state"] = "old-triage", "archived"
			flowsJSON(t, w, map[string]any{"items": []any{archived}})

			return
		}

		flowsJSON(t, w, map[string]any{"items": []any{fake.workflow()}})
	case "GET " + flowsBase:
		flowsJSON(t, w, fake.workflow())
	case "PATCH " + flowsBase:
		fake.patches.Add(1)

		if len(body.TokenBudgets) == 0 {
			flowsProblem(t, w, http.StatusBadRequest, "invalid_request", "")

			return
		}

		budgets := maps.Clone(*fake.budgets.Load())
		maps.Copy(budgets, body.TokenBudgets)
		fake.budgets.Store(&budgets)
		flowsJSON(t, w, fake.workflow())
	case "GET /v1/runs":
		flowsJSON(t, w, map[string]any{"items": []any{}})
	case "POST " + flowsBase + "/rollback":
		flowsJSON(t, w, map[string]any{"kind": "rollback", "from_version": 6, "to_version": 4})
	case "POST " + flowsBase + "/triggers/issueOpened/pause":
		flowsJSON(
			t,
			w,
			map[string]any{"name": "issueOpened", "kind": "webhook", "state": "paused", "webhook": map[string]any{
				"path": "/v1/hooks/northstar/019ad3e1", "verify": "github", "secret_status": "set",
			}},
		)
	case "POST " + flowsBase + "/triggers/gone/pause":
		flowsProblem(t, w, http.StatusConflict, "trigger_inactive", "")
	case "GET " + flowsBase + "/triggers":
		if fake.listFails.Load() {
			flowsProblem(t, w, http.StatusInternalServerError, "internal", "")

			return
		}

		flowsJSON(t, w, map[string]any{"items": []any{
			fake.schedule(),
			map[string]any{
				"name":    "issueOpened",
				"kind":    "webhook",
				"state":   "on",
				"enabled": true,
				"webhook": map[string]any{
					"path":          "/v1/hooks/northstar/019ad3e1",
					"verify":        "github",
					"secret_status": "none",
				},
			},
		}})
	case "GET " + flowsBase + "/triggers/weekdayMorning":
		flowsJSON(t, w, fake.schedule())
	case "POST " + flowsBase + "/triggers/weekdayMorning/pause":
		fake.paused.Store(true)
		flowsJSON(t, w, fake.schedule())
	case "POST " + flowsBase + "/triggers/weekdayMorning/resume":
		fake.paused.Store(false)
		flowsJSON(t, w, fake.schedule())
	case "GET " + flowsBase + "/triggers/weekdayMorning/fires":
		flowsJSON(t, w, map[string]any{"items": []any{map[string]any{
			"fire_at": "2026-11-27T09:00:00Z", "outcome": "admitted", "run_id": "019acf10-3c55",
		}}})
	case "POST " + flowsBase + "/triggers/issueOpened/rotate-secret":
		flowsJSON(t, w, map[string]any{"name": "issueOpened", "kind": "webhook", "webhook": map[string]any{
			"path": "/v1/hooks/northstar/019ad3e1", "verify": "github", "secret_status": "set", "secret": "whsec_once",
		}})
	case "GET " + flowsBase + "/triggers/issueOpened/deliveries":
		flowsJSON(t, w, map[string]any{"items": []any{map[string]any{
			"delivery": "0c51e7a2", "event": "ping", "outcome": "skipped", "reason": "ping",
			"received_at": "2026-11-28T14:06:00Z",
		}}})
	case "GET " + flowsBase + "/draft":
		flowsJSON(t, w, fake.draft())
	case "PUT " + flowsBase + "/draft":
		if body.IfRevision != fake.revision.Load() {
			flowsProblem(t, w, http.StatusConflict, "revision_conflict",
				`,"current_revision":`+itoa(int(fake.revision.Load())))

			return
		}

		source := body.Source
		fake.source.Store(&source)
		fake.revision.Add(1)
		flowsJSON(t, w, fake.draft())
	case "POST " + flowsBase + "/draft/validate":
		if problems := fake.problems(body.Source); problems != nil {
			raw, _ := sonic.Marshal(problems) //nolint:errcheck // plain maps.
			flowsProblem(t, w, http.StatusUnprocessableEntity, "validation_failed", `,"problems":`+string(raw))

			return
		}

		flowsJSON(t, w, map[string]any{"valid": true, "problems": []any{}})
	case "POST " + flowsBase + "/promote":
		if body.Version != fake.tested.Load() && body.OverrideReason == nil {
			flowsProblem(t, w, http.StatusConflict, "test_required", "")

			return
		}

		flowsJSON(t, w, map[string]any{
			"kind": "promote", "from_version": 4, "to_version": 6, "auto_rollback": map[string]any{"after": 3},
		})
	case "POST " + flowsBase + "/test-runs", "POST " + flowsBase + "/runs":
		if code := fake.refuse.Load(); code != nil {
			flowsProblem(t, w, http.StatusUnprocessableEntity, *code, "")

			return
		}

		if fake.reused.Load() {
			flowsJSON(t, w, fake.run("failed", 1))

			return
		}

		fake.reads.Store(0)
		flowsJSON(t, w, fake.run("queued", 0))
	case "GET /v1/runs/run_8x2mqa":
		run := fake.run("failed", 1)
		run["id"] = "run_8x2mqa"
		run["steps"] = []map[string]any{{
			"seq": 1, "path": "/do/4", "attempt": 1, "task": "pageOnCall", "kind": "http", "status": "failed",
			"duration_ms": 400, "started_at": "2026-11-29T09:00:06.854Z", "finished_at": "2026-11-29T09:00:07.254Z",
			"error": map[string]any{
				"type":   "http",
				"status": 401,
				"title":  "HTTP POST https://oncall.example.test/v2/pages → 401 Unauthorized.",
				"detail": `{"error":"token_scope_insufficient"}`,
			},
		}, {
			"seq": 2, "path": "/do/5", "attempt": 1, "task": "notify", "kind": "mcp", "status": "failed",
			"duration_ms": 100, "started_at": "2026-11-29T09:00:07.300Z", "finished_at": "2026-11-29T09:00:07.400Z",
			"error": map[string]any{"type": "mcp", "title": "Tool call failed", "detail": "rate limited"},
		}}
		flowsJSON(t, w, run)
	case "GET /v1/runs/run_models":
		run := fake.run("succeeded", 0)
		steps := []map[string]any{}

		for i, usage := range []map[string]any{
			{"credential_source": "workspace"},
			{"credential_source": "platform"},
			{"credential_source": "user"},
			{"credential_source": "partner_pool"},
			{"credential_source": nil},
			{"credential": "credits"},
		} {
			usage["model"], usage["input_tokens"], usage["output_tokens"] = "hep/auto", 10, 5
			steps = append(steps, map[string]any{
				"seq": i + 1, "path": "/do/" + itoa(i), "attempt": 1, "task": "classify", "kind": "llm",
				"status": "succeeded", "duration_ms": 800, "started_at": "2026-11-29T09:00:00Z",
				"finished_at": "2026-11-29T09:00:01Z", "model_usage": usage,
			})
		}

		run["steps"] = steps
		flowsJSON(t, w, run)
	case "GET /v1/runs/run_t7k2p9":
		if fake.reads.Add(1) == 1 {
			flowsJSON(t, w, fake.run("running", 1))

			return
		}

		status := "succeeded"
		if fake.fail.Load() {
			status = "failed"
		} else {
			fake.tested.Store(6)
		}

		flowsJSON(t, w, fake.run(status, 2))
	case "PUT /v1/secrets/ONCALL_TOKEN":
		fake.secrets.Store("ONCALL_TOKEN", body.Value)
		flowsJSON(t, w, map[string]any{"name": "ONCALL_TOKEN"})
	default:
		flowsProblem(t, w, http.StatusNotFound, "not_found", "")
	}
}

// TestFlowsEditTestPromote walks the mockup's first session on hep's
// sign-in: ls, pull, validate, a stale push, pull --merge, push, promote
// refused without a test, test, promote.
func TestFlowsEditTestPromote(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)
	f.login()
	f.cwd = "project"

	stdout := f.mustRun("", "flows", "ls")
	if !strings.Contains(stdout, "WORKFLOW") || !strings.Contains(stdout, "triage-inbox") ||
		!strings.Contains(stdout, "v4") || !strings.Contains(stdout, "Mon 30 Nov 09:00 Europe/Lisbon, and on webhook") {
		t.Fatalf("ls:\n%s", stdout)
	}

	fake.auths.Range(func(auth string, _ struct{}) bool {
		if !f.issuer.validAccess(auth, flowsAudience) {
			t.Error("a Flows request without a hepw-api token")
		}

		return true
	})

	if stdout = f.mustRun(
		"",
		"flows",
		"pull",
		"triage-inbox",
	); stdout != "Wrote triage-inbox.flow.yaml (draft revision 23)\n" {
		t.Fatalf("pull = %q", stdout)
	}

	if f.read("project/triage-inbox.flow.yaml") != flowsDraft {
		t.Fatal("pull did not write the draft")
	}

	// A broken secret: the validator's own words, exit usage.
	f.write("project/triage-inbox.flow.yaml", flowsDraft+"  - page:\n      token: ONCALL_TKN\n")

	stdout, stderr, code := f.run("", "flows", "validate", "triage-inbox.flow.yaml")
	if code != int(exit.Usage) || !strings.Contains(stdout,
		"triage-inbox.flow.yaml:83:24  error  secret_unknown  /do/4/pageOnCall/with/headers/authorization\n"+
			`  Unknown secret "ONCALL_TKN". Add it in Settings → Secrets, or fix the name.`) ||
		!strings.Contains(stderr, "1 error. A draft with errors can be pushed but not turned into a version.") {
		t.Fatalf("validate = %d, %q, %q", code, stdout, stderr)
	}

	edited := flowsDraft + "  - page:\n      token: ONCALL_TOKEN\n"
	f.write("project/triage-inbox.flow.yaml", edited)

	if stdout = f.mustRun("", "flows", "validate", "triage-inbox.flow.yaml"); stdout != "Valid.\n" {
		t.Fatalf("validate = %q", stdout)
	}

	// Someone else saves revision 24 meanwhile, renaming the workflow.
	theirs := strings.Replace(flowsDraft, "name: triage-inbox", "name: triage-inbox-v2", 1)
	fake.source.Store(&theirs)
	fake.revision.Store(24)

	stdout, stderr, code = f.run("", "flows", "push", "triage-inbox.flow.yaml")
	if code != int(exit.Conflict) || !strings.Contains(stderr,
		"The draft changed since you pulled it: revision 24 (you have 23).") ||
		// On QA, replacing the draft stays on QA.
		!strings.Contains(stderr, "`hep flows push triage-inbox.flow.yaml --force --env qa`") || stdout != "" {
		t.Fatalf("stale push = %d, %q, %q", code, stdout, stderr)
	}

	stdout = f.mustRun("", "flows", "pull", "triage-inbox", "--merge")
	if stdout != "Merged revision 24 into triage-inbox.flow.yaml: no overlapping changes.\n" ||
		f.read("project/triage-inbox.flow.yaml") != strings.Replace(edited, "name: triage-inbox",
			"name: triage-inbox-v2", 1) {
		t.Fatalf("pull --merge = %q:\n%s", stdout, f.read("project/triage-inbox.flow.yaml"))
	}

	if stdout = f.mustRun("", "flows", "push", "triage-inbox.flow.yaml"); stdout != "Draft saved: revision 25.\n" {
		t.Fatalf("push = %q", stdout)
	}

	_, stderr, code = f.run("", "flows", "promote", "triage-inbox", "v6", "--json")

	var refusal struct {
		Error map[string]string `json:"error"`
	}

	if code != int(exit.Blocked) || sonic.Unmarshal([]byte(stderr), &refusal) != nil ||
		refusal.Error["code"] != "blocked" || refusal.Error["problem"] != "test_required" ||
		refusal.Error["next"] != "hep flows test triage-inbox v6 --env qa" {
		t.Fatalf("promote untested = %d, %q", code, stderr)
	}

	stdout = f.mustRun("", "flows", "test", "triage-inbox", "v6")
	if !strings.HasPrefix(stdout, "Test run run_t7k2p9 of v6\n  ✓ fetchIssues") ||
		!strings.Contains(stdout, "✓ classify") || strings.Count(stdout, "fetchIssues") != 1 ||
		!strings.Contains(stdout, "Passed in 7.1 s\nhttps://app.flows.qa.hep.dev/runs/run_t7k2p9\n") {
		t.Fatalf("test:\n%s", stdout)
	}

	stdout = f.mustRun("", "flows", "promote", "triage-inbox", "v6")
	if stdout != "Promoted v6 (was v4). You're recorded as accountable.\n"+
		"Triggers on: weekdayMorning (schedule), issueOpened (GitHub webhook).\n"+
		"webhook issueOpened: no secret yet, generate one: "+
		"hep flows triggers rotate triage-inbox issueOpened --json > issue-opened-secret.json\n"+
		"Automatic rollback to v4 after 3 failed runs.\n" {
		t.Fatalf("promote = %q", stdout)
	}
}

// TestFlowsMergeConflict: overlapping edits leave the file as it was, with
// the conflict code.
func TestFlowsMergeConflict(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}
	f.cwd = "project"
	f.mustRun("", "flows", "pull", "triage-inbox")

	ours := strings.Replace(flowsDraft, "call: mcp", "call: http", 1)
	f.write("project/triage-inbox.flow.yaml", ours)

	theirs := strings.Replace(flowsDraft, "call: mcp", "call: llm", 1)
	fake.source.Store(&theirs)
	fake.revision.Store(24)

	_, stderr, code := f.run("", "flows", "pull", "triage-inbox")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "--merge") {
		t.Fatalf("pull over edits = %d, %q", code, stderr)
	}

	_, stderr, code = f.run("", "flows", "pull", "triage-inbox", "--merge")
	if code != int(exit.Conflict) || !strings.Contains(stderr, "overlap at line 5") ||
		f.read("project/triage-inbox.flow.yaml") != ours {
		t.Fatalf("conflicting merge = %d, %q", code, stderr)
	}
}

// TestFlowsKeyAndFailedTest: HEP_FLOWS_API_KEY replaces the sign-in, and a
// failed test run exits 1.
func TestFlowsKeyAndFailedTest(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	fake.fail.Store(true)

	stdout, _, code := f.run("", "flows", "test", "triage-inbox", "v6", "--json")

	var result struct {
		Status     string `json:"status"`
		Promotable bool   `json:"promotable"`
	}

	if code != int(exit.Failure) || sonic.Unmarshal([]byte(stdout), &result) != nil || result.Status != "failed" ||
		result.Promotable {
		t.Fatalf("failed test = %d, %q", code, stdout)
	}

	if _, ok := fake.auths.Load("Bearer " + flowsKey); !ok || fake.auths.Size() != 1 {
		t.Fatal("the key was not the only credential sent")
	}
}

// TestFlowsKeyRefusals: HEP_FLOWS_API_KEY takes only a hep_ key, refusing a
// retired hep-v1- key unsent; a refused key says to make one in Accounts; a
// missing grant is named only when the catalog knows it. No output ever
// holds the key, and a set but blank variable never falls back to the
// sign-in.
func TestFlowsKeyRefusals(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)

	run := func(key, stdin string, args ...string) (string, int) {
		t.Helper()

		f.env = map[string]string{"HEP_FLOWS_API_KEY": key}

		stdout, stderr, code := f.run(stdin, args...)
		if trimmed := strings.TrimSpace(key); trimmed != "" && strings.Contains(stdout+stderr, trimmed) {
			t.Fatalf("%v echoed the key: %q %q", args, stdout, stderr)
		}

		return stderr, code
	}

	stderr, code := run("hep-v1-retiredkey0123456789", "", "flows", "ls")
	if code != int(exit.Auth) || !strings.Contains(stderr, "not a hep_ key") || fake.auths.Size() != 0 {
		t.Fatalf("hep-v1- key = %d, %q", code, stderr)
	}

	f.login()

	stderr, code = run("  ", "", "flows", "ls")
	if code != int(exit.Auth) || !strings.Contains(stderr, "not a hep_ key") || fake.auths.Size() != 0 {
		t.Fatalf("blank key with a sign-in = %d, %q", code, stderr)
	}

	stderr, code = run("hep_"+strings.Repeat("x", 88), "", "flows", "ls")
	if code != int(exit.Auth) || !strings.Contains(stderr, "unknown, expired or revoked") ||
		!strings.Contains(stderr, "API keys") || strings.Contains(stderr, "hep login") {
		t.Fatalf("unknown key = %d, %q", code, stderr)
	}

	if _, code = run(flowsReadKey, "", "flows", "ls"); code != 0 {
		t.Fatalf("ls with a read key = %d", code)
	}

	stderr, code = run(flowsReadKey, "s3cr3t-value\n", "flows", "secrets", "set", "ONCALL_TOKEN")
	if code != int(exit.Auth) || !strings.Contains(stderr, "lacks the flows.write_secrets grant") ||
		!strings.Contains(stderr, "API keys") || strings.Contains(stderr, "server detail") {
		t.Fatalf("secrets set without the grant = %d, %q", code, stderr)
	}

	stderr, code = run(flowsReadKey, "", "flows", "promote", "triage-inbox", "v6", "--json")
	if code != int(exit.Auth) || !strings.Contains(stderr, `"problem":"grant_required"`) ||
		strings.Contains(stderr, "made_up") {
		t.Fatalf("promote without the grant = %d, %q", code, stderr)
	}
}

// TestFlowsSecretFromStdin: a secret's value comes from stdin, never argv,
// and never reaches the output.
func TestFlowsSecretFromStdin(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	stdout, stderr, code := f.run("s3cr3t-value\n", "flows", "secrets", "set", "ONCALL_TOKEN")
	if value, _ := fake.secrets.Load("ONCALL_TOKEN"); code != 0 || value != "s3cr3t-value" ||
		strings.Contains(stdout+stderr, "s3cr3t") {
		t.Fatalf("secrets set = %d, %q, %q", code, stdout, stderr)
	}
}

// TestFlowsWithoutSignIn: no sign-in and no key is the auth code, before
// any request.
func TestFlowsWithoutSignIn(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)

	_, stderr, code := f.run("", "flows", "ls")
	if code != int(exit.Auth) || fake.auths.Size() != 0 {
		t.Fatalf("ls without sign-in = %d, %q", code, stderr)
	}

	if f.ring.secrets[credentials.Service+"/session-qa.hep.dev"] != "" {
		t.Fatal("a sign-in appeared")
	}
}

// TestFlowsArchivedSlug: an archived workflow resolves by its slug too; an
// unknown slug is not found and not echoed.
func TestFlowsArchivedSlug(t *testing.T) {
	t.Parallel()

	f, _ := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	if stdout := f.mustRun("", "flows", "get", "old-triage"); !strings.Contains(stdout, "State: archived") {
		t.Fatalf("get archived:\n%s", stdout)
	}

	_, stderr, code := f.run("", "flows", "get", "no-such-flow")
	if code != int(exit.NotFound) || strings.Contains(stderr, "no-such-flow") {
		t.Fatalf("get unknown = %d, %q", code, stderr)
	}
}

// TestFlowsLogsStepErrors: a step error's title and detail join with one
// period: none is added after a title that already ends its sentence.
func TestFlowsLogsStepErrors(t *testing.T) {
	t.Parallel()

	f, _ := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	stdout := f.mustRun("", "flows", "logs", "run_8x2mqa")
	if !strings.Contains(stdout, "\n              HTTP POST https://oncall.example.test/v2/pages → 401 Unauthorized. "+
		`{"error":"token_scope_insufficient"}`+"\n") ||
		!strings.Contains(
			stdout,
			"\n              Tool call failed. rate limited\n",
		) || strings.Contains(stdout, "..") {
		t.Fatalf("logs:\n%s", stdout)
	}
}

// TestFlowsJSONErrorOrder: a --json refusal's error members always come in
// the order code, message, problem, next.
func TestFlowsJSONErrorOrder(t *testing.T) {
	t.Parallel()

	f, _ := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	const want = `{"error":{"code":"blocked","message":"v6 has no passing test run. Test it first: ` +
		"`hep flows test triage-inbox v6 --env qa`" + `\n(Owners and admins can promote without one: --override-reason \"…\")",` +
		`"problem":"test_required","next":"hep flows test triage-inbox v6 --env qa"}}` + "\n"

	for range 20 {
		_, stderr, code := f.run("", "flows", "promote", "triage-inbox", "v6", "--json")
		if code != int(exit.Blocked) || stderr != want {
			t.Fatalf("promote --json = %d, %q", code, stderr)
		}
	}

	_, stderr, _ := f.run("", "flows", "--json", "bogus")
	if !strings.HasPrefix(stderr, `{"error":{"code":"usage","message":`) || strings.Contains(stderr, "problem") {
		t.Fatalf("usage --json = %q", stderr)
	}
}

// TestFlowsTriggers walks the mockup's triggers session: the list, add
// refused for the definition, pause, resume, fires, deliveries, and rotate,
// whose secret goes only to --json off a terminal.
func TestFlowsTriggers(t *testing.T) {
	t.Parallel()

	f, _ := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	stdout := f.mustRun("", "flows", "triggers", "triage-inbox")
	for _, want := range []string{
		"NAME            KIND      VERIFY  WHEN                               STATE      NEXT\n",
		"weekdayMorning  schedule  —       0 9 * * 1-5 Europe/Lisbon          on         Mon 30 Nov 09:00 Europe/Lisbon\n",
		"issueOpened     webhook   github  POST /v1/hooks/northstar/019ad3e1  no secret  —\n",
		"manual          —         —       console, CLI, MCP, API             on         —\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("triggers:\n%s", stdout)
		}
	}

	_, stderr, code := f.run("", "flows", "triggers", "add", "triage-inbox", "--webhook")
	if code != int(exit.Usage) || !strings.Contains(stderr, "hep: triggers are part of the workflow definition: "+
		"add one under triggers in the YAML (hep flows pull triage-inbox), then version, test and promote it.") {
		t.Fatalf("triggers add = %d, %q", code, stderr)
	}

	if stdout = f.mustRun("", "flows", "triggers", "pause", "triage-inbox", "weekdayMorning"); stdout !=
		"Paused weekdayMorning. Its fire times pass without a run until you resume it.\n" {
		t.Fatalf("pause = %q", stdout)
	}

	if stdout = f.mustRun("", "flows", "triggers", "resume", "triage-inbox", "weekdayMorning"); stdout !=
		"Resumed weekdayMorning. Next: Mon 30 Nov 09:00 Europe/Lisbon\n" {
		t.Fatalf("resume = %q", stdout)
	}

	if stdout = f.mustRun("", "flows", "triggers", "fires", "triage-inbox", "weekdayMorning"); stdout !=
		"FIRE TIME                       OUTCOME   RUN\nFri 27 Nov 09:00 Europe/Lisbon  admitted  019acf10-3c55\n" {
		t.Fatalf("fires = %q", stdout)
	}

	if stdout = f.mustRun("", "flows", "triggers", "deliveries", "triage-inbox", "issueOpened"); stdout !=
		"RECEIVED          EVENT  OUTCOME        DELIVERY  RUN\n"+
			"Sat 28 Nov 14:06  ping   skipped: ping  0c51e7a2  —\n" {
		t.Fatalf("deliveries = %q", stdout)
	}

	// The secret never reaches a terminal, nor text output.
	for _, terminal := range []bool{true, false} {
		f.terminal = terminal

		args := []string{"flows", "triggers", "rotate", "triage-inbox", "issueOpened"}
		if terminal {
			args = append(args, "--json")
		}

		stdout, stderr, code = f.run("", args...)
		if code != int(exit.Blocked) || strings.Contains(stdout+stderr, "whsec_once") ||
			!strings.Contains(stderr, "hep flows triggers rotate WORKFLOW NAME --json > secret.json") {
			t.Fatalf("rotate (terminal %v) = %d, %q, %q", terminal, code, stdout, stderr)
		}
	}

	if stdout = f.mustRun(
		"",
		"flows",
		"triggers",
		"rotate",
		"triage-inbox",
		"issueOpened",
		"--json",
	); !strings.Contains(stdout, `"secret":"whsec_once"`) ||
		!strings.Contains(stdout, `"url":"https://gw.flows.qa.hep.dev/v1/hooks/northstar/019ad3e1"`) {
		t.Fatalf("rotate --json = %q", stdout)
	}

	if stdout = f.mustRun("", "flows", "triggers", "pause", "triage-inbox", "issueOpened"); stdout !=
		"Paused issueOpened. Its deliveries start no run until you resume it.\n" {
		t.Fatalf("pause webhook = %q", stdout)
	}

	_, stderr, code = f.run("", "flows", "triggers", "pause", "triage-inbox", "gone")
	if code != int(exit.Blocked) || !strings.Contains(stderr,
		"The active version has no trigger by that name; list them: hep flows triggers ID") {
		t.Fatalf("pause inactive = %d, %q", code, stderr)
	}

	_, stderr, code = f.run("", "flows", "triggers", "rotate", "triage-inbox")
	if code != int(exit.Usage) || !strings.Contains(stderr, "usage: hep flows triggers rotate ID NAME") {
		t.Fatalf("rotate usage = %d, %q", code, stderr)
	}
}

// TestFlowsRollbackTriggers: rollback prints the triggers it turns on and
// the paused ones; when listing them fails after the API accepted the
// rollback, a note goes to stderr and it still succeeds.
func TestFlowsRollbackTriggers(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	fake.paused.Store(true)

	if stdout := f.mustRun("", "flows", "rollback", "triage-inbox"); stdout !=
		"Rolled back to v4 (was v6). No test needed: v4 ran in production before.\n"+
			"Triggers on: issueOpened (GitHub webhook).\n"+
			"Still paused: weekdayMorning.\n"+
			"webhook issueOpened: no secret yet, generate one: "+
			"hep flows triggers rotate triage-inbox issueOpened --json > issue-opened-secret.json\n"+
			"Runs in progress finish on v6.\n" {
		t.Fatalf("rollback = %q", stdout)
	}

	fake.listFails.Store(true)

	stdout, stderr, code := f.run("", "flows", "rollback", "triage-inbox")
	if code != 0 || !strings.Contains(stdout, "Runs in progress finish on v6.") || !strings.Contains(stderr,
		"hep: could not list its triggers now; see them with hep flows triggers triage-inbox") {
		t.Fatalf("rollback, listing failed = %d, %q, %q", code, stdout, stderr)
	}
}
