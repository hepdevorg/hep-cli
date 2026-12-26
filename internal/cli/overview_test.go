package cli_test

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	spendingRead  = "GET /v1/session/spending"
	approvalsRead = "GET /v1/proposals?limit=200&queue=mine"
	healthRead    = "GET /v1/health?limit=1"
	activityRead  = "POST /v1/activity"
	projectRead   = "GET /v1/vault/projects/hep-plugin/?limit=1"
	todoRead      = "GET /v1/items?assignee=any&kind=decision&status=open"
	skillsRead    = "GET /v1/skills?limit=200"
	agentsRead    = "GET /v1/agents?limit=200"
	serversRead   = "GET /v1/servers?limit=50&scope=workspace"
)

// overviewAudiences are the only requests `hep overview` may send to a
// product, all of them reads, with the audience each token must be for.
var overviewAudiences = map[string]string{
	spendingRead: gatewayAudience, approvalsRead: approvalsAudience, healthRead: brainAudience,
	activityRead: brainAudience, projectRead: brainAudience, todoRead: todoAudience,
	skillsRead: registryAudience, agentsRead: registryAudience, serversRead: hepmAudience,
}

// overviewSections names the read that decides each section's state.
var overviewSections = map[string]string{
	"spending": spendingRead, "approvals": approvalsRead, "brain": healthRead, "todo": todoRead,
	"registry": skillsRead, "mcp": serversRead,
}

type overviewFixture struct {
	*fixture
	overviewAnswers

	// served is what the products answer from: a copy of overviewAnswers made
	// for each run, because a request hep gave up on can outlive its run.
	served   atomic.Pointer[overviewAnswers]
	received atomic.Pointer[[]string]
}

type overviewAnswers struct {
	// answers are the products' JSON answers by request; one without an entry
	// is 404.
	answers map[string]string
	// status replaces a request's 200, and hangs keeps it unanswered until hep
	// gives up.
	status map[string]int
	hangs  map[string]bool
	// extra are reads a test allows beside overviewAudiences.
	extra map[string]string
	// onRequest runs before a request is answered.
	onRequest map[string]func()
}

func (f *overviewFixture) run(stdin string, args ...string) (stdout, stderr string, code int) {
	f.t.Helper()

	f.served.Store(&overviewAnswers{
		answers: maps.Clone(f.answers), status: maps.Clone(f.status), hangs: maps.Clone(f.hangs),
		onRequest: maps.Clone(f.onRequest), extra: maps.Clone(f.extra),
	})

	return f.fixture.run(stdin, args...)
}

func (f *overviewFixture) mustRun(stdin string, args ...string) string {
	f.t.Helper()

	stdout, stderr, code := f.run(stdin, args...)
	if code != 0 {
		f.t.Fatalf("%q = %d, %q, %q", args, code, stdout, stderr)
	}

	return stdout
}

// newOverviewFixture is signed in to Acme QA with every product answering.
func newOverviewFixture(t *testing.T) *overviewFixture {
	t.Helper()

	f := &overviewFixture{fixture: newFixture(t)}
	f.status, f.hangs, f.extra = map[string]int{}, map[string]bool{}, map[string]string{}
	// The in-memory keyring is not safe for reads at the same time.
	f.keyringDown = true
	f.overviewLimit = 20 * time.Second
	f.answers = map[string]string{
		spendingRead: `{"as_of":"2026-12-22T20:00:00Z","period":"month","resets_at":"2027-01-01T00:00:00Z",` +
			`"spent":{"micros":45604321,"unknown":2},"today":{"micros":2500000,"unknown":1},"budgets":[` +
			`{"shared":false,"period":"day","resets_at":"2026-12-23T00:00:00Z","action":"hard",` +
			`"limit_micros":5000000,"spent":{"micros":1230000,"unknown":0}},` +
			`{"shared":false,"period":"month","action":"hard","limit_micros":100000000,` +
			`"spent":{"micros":45604321,"unknown":2}},` +
			`{"shared":true,"period":"week","remaining_percent":40}]}`,
		approvalsRead: `{"proposals":[` +
			`{"id":"newer","title":"Newer","project":"Suite","updated_at":"2026-12-21T10:00:00Z"},` +
			`{"id":"older","title":"Older","project":"","updated_at":"2026-12-01T10:00:00Z"}],` +
			`"counts":{"pending":7,"mine":2,"closed":40}}`,
		healthRead: `{"counts":{"never_used":9,"stale":8,"pending_retirement":7,"mandatory_flagged":6,` +
			`"quarantined":1,"suspended":1,"contested":2,"provisional":5},"composition":[` +
			`{"level":"company","kind":"decision","state":"accepted","count":100},` +
			`{"level":"project","kind":"learning","state":"contested","count":28}],"items":[]}`,
		activityRead: `{"items":[{"item_id":"a"},{"item_id":"b"},{"item_id":"a"}]}`,
		projectRead:  `{"entries":[]}`,
		todoRead: `{"items":[{"id":"HEP-12","title":"Second","category":"open"},` +
			`{"id":"HEP-3","title":"First","category":"open"}]}`,
		skillsRead: `{"skills":[` + registryRow("pdf", "approved", 1) + "," + registryRow("xlsx", "approved", 3) + `]}`,
		agentsRead: `{"agents":[` + registryRow("reviewer", "approved", 1) + `]}`,
		serversRead: mcpPage(
			"",
			mcpServer("linear", "connected", "none", "12"),
			mcpServer("notion", "needs_connecting", "connect", "null"),
			mcpServer("wiki", "needs_setup", "set_up", "null"),
			mcpServer("docs", "needs_setup", "ask", "null"),
		),
	}

	products := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(products.Close)

	f.env = config.Source{
		"HEP_GATEWAY_URL": products.URL, "HEP_APPROVALS_API_URL": products.URL,
		"HEP_BRAIN_API_URL": products.URL, "HEP_TODO_API_URL": products.URL,
		"HEP_REGISTRY_API_URL": products.URL, "HEP_MCP_URL": products.URL,
	}
	f.login()

	return f
}

func (f *overviewFixture) serve(w http.ResponseWriter, r *http.Request) {
	request := r.Method + " " + r.URL.RequestURI()
	appendTo(&f.received, request)

	served := f.served.Load()

	audience, allowed := overviewAudiences[request]
	if !allowed {
		audience, allowed = served.extra[request]
	}

	if !allowed {
		f.t.Errorf("overview sent %s, which is not one of its reads", request)
	}

	if !f.issuer.validAccess(r.Header.Get("Authorization"), audience) {
		f.t.Errorf("%s was not sent with the sign-in's token for %s", request, audience)
	}

	if hook := served.onRequest[request]; hook != nil {
		hook()
	}

	if served.hangs[request] {
		// The server notices that hep hung up only once the body is read.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}

		<-r.Context().Done()

		return
	}

	answer, found := served.answers[request]

	w.Header().Set("Content-Type", "application/json")

	switch status := served.status[request]; {
	case status != 0:
		w.WriteHeader(status)
	case !found:
		w.WriteHeader(http.StatusNotFound)
	}

	//nolint:errcheck,gosec // hep may have hung up on a read it no longer waits for.
	io.WriteString(w, answer)
}

// overview is the report of `hep overview --json`, which always exits 0.
func (f *overviewFixture) overview(args ...string) map[string]map[string]any {
	f.t.Helper()

	stdout := f.mustRun("", append([]string{"overview", "--json"}, args...)...)
	if strings.Count(stdout, "\n") != 1 || strings.Contains(stdout, issuerEmail) {
		f.t.Fatalf("the report is not one line without an email: %q", stdout)
	}

	return overviewObjects(f.t, stdout)
}

// overviewObjects are the report's sections and workspace.
func overviewObjects(t *testing.T, stdout string) map[string]map[string]any {
	t.Helper()

	var report map[string]any
	if err := sonic.Unmarshal([]byte(stdout), &report); err != nil {
		t.Fatalf("%v in %q", err, stdout)
	}

	objects := map[string]map[string]any{}

	for name, value := range report {
		if fields := object(value); fields != nil {
			objects[name] = fields
		}
	}

	return objects
}

// object and list are value as a JSON object or array, nil when it is neither.
func object(value any) map[string]any {
	if fields, ok := value.(map[string]any); ok {
		return fields
	}

	return nil
}

func list(value any) []any {
	if values, ok := value.([]any); ok {
		return values
	}

	return nil
}

func text(value any) string {
	if s, ok := value.(string); ok {
		return s
	}

	return ""
}

// onlyState fails unless section says state and nothing that looks read.
func onlyState(t *testing.T, name string, section map[string]any, state string) {
	t.Helper()

	link, linked := section["url"].(string)
	if section["state"] != state || len(section) != 2 || !linked || !strings.HasPrefix(link, "https://app.") {
		t.Errorf("%s = %v, want only the state %s and its link", name, section, state)
	}
}

func TestOverviewReport(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.now = func() time.Time { return time.Date(2026, 12, 22, 20, 0, 0, 5, time.UTC) }
	f.issuer.offset.Store(int64(time.Until(f.now())))
	f.login("--replace")

	// A key can belong to another workspace: only the sign-in is used.
	for _, product := range []string{"BRAIN", "TODO", "APPROVALS"} {
		f.env["HEP_"+product+"_API_KEY"] = "hep_" + strings.Repeat("a", 88)
	}

	stdout := f.mustRun("", "overview", "--json", "--project", "hep-plugin")

	const want = `{"schema":"hep.overview/v1","env":"qa","checked_at":"2026-12-22T20:00:00Z",` +
		`"workspace":{"id":"` + acmeWorkspace + `","name":"Acme QA"},` +
		`"spending":{"state":"ok","today_usd":"2.50","today_unpriced_requests":1,` +
		`"month_usd":"45.604321","unpriced_requests":2,"budgets":[` +
		`{"name":"Yours","kind":"own","period":"day","used_percent":24,"used_usd":"1.23","limit_usd":"5.00",` +
		`"resets_at":"2026-12-23T00:00:00Z"},` +
		`{"name":"Yours","kind":"own","period":"month","used_percent":45,"used_usd":"45.604321",` +
		`"unpriced_requests":2,"limit_usd":"100.00"},` +
		`{"name":"Shared","kind":"shared","period":"week","used_percent":60}],` +
		`"url":"https://app.llm.qa.hep.dev/?section=analytics&view=plans&workspace=` + acmeWorkspace + `"},` +
		`"approvals":{"state":"ok","waiting":2,"more":false,"items":[` +
		`{"id":"older","title":"Older","updated_at":"2026-12-01T10:00:00Z",` +
		`"url":"https://app.approvals.qa.hep.dev/proposals/older"},` +
		`{"id":"newer","title":"Newer","project":"Suite","updated_at":"2026-12-21T10:00:00Z",` +
		`"url":"https://app.approvals.qa.hep.dev/proposals/newer"}],` +
		`"url":"https://app.approvals.qa.hep.dev/proposals?queue=mine"},` +
		`"brain":{"state":"ok","entries":128,"needs_attention":4,"changed_7d":2,"changed_7d_more":false,` +
		`"project":{"slug":"hep-plugin","exists":true},"url":"https://app.brain.qa.hep.dev/brain"},` +
		`"todo":{"state":"ok","scope":"workspace","decisions":2,"more":false,"items":[` +
		`{"id":"HEP-3","title":"First"},{"id":"HEP-12","title":"Second"}],` +
		`"url":"https://app.todo.qa.hep.dev/inbox"},` +
		`"registry":{"state":"ok","skills":2,"subagents":1,"more":false,` +
		`"url":"https://app.registry.qa.hep.dev/skills?state=approved"},` +
		`"mcp":{"state":"ok","connected":1,"needs_you":2,"more":false,` +
		`"url":"https://app.mcp.qa.hep.dev/connections?workspace=` + acmeWorkspace + `"}}` + "\n"

	if stdout != want {
		t.Errorf("overview --json =\n%s\nwant\n%s", stdout, want)
	}

	// serve checks each request's method, path and token.
	if got := slices.Sorted(slices.Values(listOf(&f.received))); !slices.Equal(got,
		slices.Sorted(maps.Keys(overviewAudiences))) {
		t.Errorf("requests = %q", got)
	}
}

func TestOverviewSectionStates(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	good := maps.Clone(f.answers)

	for _, tc := range []struct {
		want, answer string
		status       int
	}{
		{want: "signed_out", status: http.StatusUnauthorized},
		{want: "signed_out", status: http.StatusForbidden},
		{want: "unsupported", status: http.StatusNotFound},
		{want: "unsupported", status: http.StatusBadRequest},
		{want: "unavailable", status: http.StatusInternalServerError},
		{want: "unavailable", status: http.StatusServiceUnavailable},
		{want: "unavailable", answer: "<html>"},
	} {
		for section, request := range overviewSections {
			f.answers, f.status = maps.Clone(good), map[string]int{request: tc.status}
			if tc.answer != "" || tc.status != 0 {
				f.answers[request] = tc.answer
			}

			report := f.overview()

			for name := range overviewSections {
				if name == section {
					onlyState(t, name+" after "+strconv.Itoa(tc.status)+tc.answer, report[name], tc.want)
				} else if report[name]["state"] != "ok" {
					t.Errorf("%s failing made %s %v", section, name, report[name])
				}
			}
		}
	}
}

// TestOverviewNeverShowsAnUnreadZero: a missing field is absent or makes the
// section unavailable; an answer that says zero stays zero.
func TestOverviewNeverShowsAnUnreadZero(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	for _, request := range overviewSections {
		f.answers[request] = `{}`
	}

	delete(f.answers, activityRead)

	report := f.overview()
	onlyState(t, "brain", report["brain"], "ok")

	for _, name := range []string{"spending", "approvals", "todo"} {
		onlyState(t, name, report[name], "unavailable")
	}

	onlyState(t, "registry", report["registry"], "unavailable")
	onlyState(t, "mcp", report["mcp"], "unavailable")

	// Requests without a known charge are not free ones.
	f.answers[spendingRead] = `{"period":"month","spent":{"micros":0,"unknown":3},` +
		`"today":{"micros":0,"unknown":2},"budgets":[` +
		`{"shared":false,"period":"day","limit_micros":5000000,"spent":{"micros":0,"unknown":1}}]}`
	spending := f.overview()["spending"]

	budgets := list(spending["budgets"])
	if len(budgets) != 1 || spending["unpriced_requests"] != 3.0 {
		t.Fatalf("spending = %v", spending)
	}

	budget := object(budgets[0])
	if spending["today_unpriced_requests"] != 2.0 || budget["unpriced_requests"] != 1.0 {
		t.Errorf("spending = %v does not say what its amounts leave out", spending)
	}

	for _, unread := range []any{
		spending["month_usd"], spending["today_usd"], budget["used_percent"], budget["used_usd"],
	} {
		if unread != nil {
			t.Errorf("spending = %v shows an amount it does not know", spending)
		}
	}

	f.answers = map[string]string{
		spendingRead: `{"period":"month","spent":{"micros":0,"unknown":0},"today":{"micros":0,"unknown":0},` +
			`"budgets":[]}`,
		approvalsRead: `{"proposals":[],"counts":{"pending":4,"mine":0,"closed":0}}`,
		healthRead:    `{"counts":{"quarantined":0,"suspended":0,"contested":0},"composition":[],"items":[]}`,
		activityRead:  `{"items":[]}`,
		todoRead:      `{"items":[]}`,
		skillsRead:    `{"skills":[]}`,
		agentsRead:    `{"agents":[]}`,
		serversRead:   mcpPage(""),
	}

	report = f.overview()
	for _, read := range []struct {
		got  any
		want string
	}{
		{report["spending"]["month_usd"], `"0.00"`},
		{report["spending"]["today_usd"], `"0.00"`},
		{report["spending"]["budgets"], `[]`},
		{report["approvals"]["waiting"], `0`},
		{report["approvals"]["items"], `[]`},
		{report["brain"]["entries"], `0`},
		{report["brain"]["needs_attention"], `0`},
		{report["brain"]["changed_7d"], `0`},
		{report["todo"]["decisions"], `0`},
		{report["todo"]["items"], `[]`},
		{report["registry"]["skills"], `0`},
		{report["registry"]["subagents"], `0`},
		{report["mcp"]["connected"], `0`},
		{report["mcp"]["needs_you"], `0`},
	} {
		if got, err := sonic.MarshalString(read.got); err != nil || got != read.want {
			t.Errorf("a zero the service gave reads %s, want %s", got, read.want)
		}
	}
}

// TestOverviewTodayFromAnOlderGateway: one that does not answer today tells it
// only through a daily budget of the person's own.
func TestOverviewTodayFromAnOlderGateway(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	const month = `{"period":"month","spent":{"micros":9000000,"unknown":0},"budgets":[`

	f.answers[spendingRead] = month + `{"shared":true,"period":"day","remaining_percent":50},` +
		`{"shared":false,"period":"day","limit_micros":5000000,"spent":{"micros":1230000,"unknown":4}}]}`

	if spending := f.overview()["spending"]; spending["today_usd"] != "1.23" ||
		spending["today_unpriced_requests"] != 4.0 {
		t.Errorf("spending with a daily budget = %v", spending)
	}

	f.answers[spendingRead] = month + `{"shared":true,"period":"day","remaining_percent":50}]}`

	if spending := f.overview()["spending"]; spending["state"] != "ok" || spending["today_usd"] != nil {
		t.Errorf("spending without one = %v", spending)
	}
}

func TestOverviewSlowServicesDoNotHoldBackTheOthers(t *testing.T) {
	t.Parallel()

	// The others have the limit that people do, so that a busy machine is not taken
	// for a service held back; the slow ones wait for it side by side.
	const limit = 4 * time.Second

	for section, request := range overviewSections {
		t.Run(section, func(t *testing.T) {
			t.Parallel()

			f := newOverviewFixture(t)
			f.overview()

			f.overviewLimit, f.hangs = limit, map[string]bool{request: true}
			report := f.overview()

			for name := range overviewSections {
				if name == section {
					onlyState(t, name, report[name], "unavailable")
				} else if report[name]["state"] != "ok" {
					t.Errorf("a slow %s made %s %v", section, name, report[name])
				}
			}
		})
	}

	// A slow extra read costs its field only.
	t.Run("extra reads", func(t *testing.T) {
		t.Parallel()

		f := newOverviewFixture(t)
		f.overview()

		f.overviewLimit, f.hangs = limit, map[string]bool{activityRead: true, projectRead: true}

		brain := f.overview("--project", "hep-plugin")["brain"]
		project := object(brain["project"])

		if brain["state"] != "ok" || brain["entries"] != 128.0 || brain["changed_7d"] != nil ||
			project["slug"] != "hep-plugin" || project["exists"] != nil {
			t.Errorf("brain with slow extras = %v", brain)
		}
	})
}

// TestOverviewWithEveryServiceSlow: each section then says so for itself.
func TestOverviewWithEveryServiceSlow(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overview()

	f.overviewLimit = 500 * time.Millisecond
	f.hangs = map[string]bool{
		spendingRead: true, approvalsRead: true, healthRead: true, todoRead: true, agentsRead: true,
		serversRead: true,
	}
	report := f.overview()

	for name := range overviewSections {
		onlyState(t, name, report[name], "unavailable")
	}
}

func TestOverviewSignedOut(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	allSignedOut := func(why string, report map[string]map[string]any) {
		t.Helper()

		for name := range overviewSections {
			onlyState(t, name+" "+why, report[name], "signed_out")
		}

		if len(listOf(&f.received)) != 0 {
			t.Errorf("%s: requests = %q", why, listOf(&f.received))
		}
	}

	// The QA sign-in is not production's.
	report := f.overview("--env", "prod")
	allSignedOut("in another environment", report)

	if _, named := report["workspace"]; named {
		t.Errorf("a signed-out report names a workspace: %v", report)
	}

	opened := false
	f.openURL = func(context.Context, string) error {
		opened = true

		return nil
	}

	f.issuer.ended.Store(true)

	report = f.overview()
	allSignedOut("after the issuer ended it", report)

	if _, named := report["workspace"]; named {
		t.Errorf("an ended sign-in names a workspace: %v", report)
	}

	if out := f.mustRun("", "overview"); strings.Count(out, "sign in: hep login --env qa") != len(overviewSections) {
		t.Errorf("text without a sign-in:\n%s", out)
	}

	if opened || f.issuer.redemptions.Load() != 1 {
		t.Error("overview started a sign-in")
	}
}

func TestOverviewWithoutAWorkspace(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	none := ""
	f.issuer.workspace.Store(&none)
	f.login("--replace")

	report := f.overview()
	for name := range overviewSections {
		onlyState(t, name, report[name], "signed_out")
	}

	if _, named := report["workspace"]; named || len(listOf(&f.received)) != 0 {
		t.Errorf("without a workspace: %v, requests %q", report, listOf(&f.received))
	}

	if out := f.mustRun("", "overview"); !strings.Contains(out, "No workspace selected · qa\n") ||
		strings.Contains(out, "hep login") {
		t.Errorf("text without a workspace:\n%s", out)
	}
}

// TestOverviewUsesStoredTokens: a panel that asks often does not renew a
// token that still lasts.
func TestOverviewUsesStoredTokens(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overview()
	f.shift(10 * time.Minute)

	before := f.issuer.refreshes.Load()

	if report := f.overview(); report["spending"]["state"] != "ok" || f.issuer.refreshes.Load() != before {
		t.Errorf("overview renewed %d stored tokens: %v", f.issuer.refreshes.Load()-before, report)
	}
}

func TestOverviewSignInWithoutOneProduct(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.issuer.refuse(todoAudience)

	report := f.overview()
	onlyState(t, "todo", report["todo"], "signed_out")

	for _, name := range []string{"spending", "approvals", "brain"} {
		if report[name]["state"] != "ok" {
			t.Errorf("%s = %v", name, report[name])
		}
	}
}

// TestOverviewRenewsARefusedToken: a cached token a service refuses is
// replaced once.
func TestOverviewRenewsARefusedToken(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overview()

	before := f.issuer.refreshes.Load()
	f.status[healthRead] = http.StatusUnauthorized

	onlyState(t, "brain", f.overview()["brain"], "signed_out")

	if got := f.issuer.refreshes.Load() - before; got != 1 {
		t.Errorf("a refused token was renewed %d times", got)
	}
}

func TestOverviewUntrustedTextAndLimits(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	const hostile = "\\u001b[31mRed\\u202e\\nline\\u2028two\\u0000"

	var proposals, decisions []string

	for i := range 8 {
		id := strconv.Itoa(i)
		// Listed last changed first, as both services do.
		proposals = append(proposals, `{"id":"p`+id+`","title":"`+hostile+strings.Repeat("é", 300)+
			`","project":"`+hostile+`","updated_at":"2026-12-0`+strconv.Itoa(9-i)+`T00:00:00Z"}`)
		decisions = append(decisions, `{"id":"HEP-`+id+`","title":"`+hostile+`"}`)
	}

	proposals = append(proposals, `{"id":"../../evil?x","title":"bad","updated_at":"2020-01-01T00:00:00Z"}`)
	decisions = append(decisions, `{"id":"HEP\u001b-1","title":"bad"}`)

	f.answers[approvalsRead] = `{"proposals":[` + strings.Join(proposals, ",") + `],"counts":{"mine":9}}`
	f.answers[todoRead] = `{"items":[` + strings.Join(decisions, ",") + `]}`

	report := f.overview()

	for section, want := range map[string][]string{
		"approvals": {"p7", "p6", "p5", "p4", "p3"}, "todo": {"HEP-7", "HEP-6", "HEP-5", "HEP-4", "HEP-3"},
	} {
		var ids []string

		for _, value := range list(report[section]["items"]) {
			item := object(value)
			title := text(item["title"])
			ids = append(ids, text(item["id"]))

			if !strings.HasPrefix(title, "[31mRed line two") || len(title) > 200 || !utf8.ValidString(title) ||
				strings.ContainsAny(title, "\x1b\u202e\u2028\x00\n") {
				t.Errorf("%s title = %q", section, title)
			}
		}

		if !slices.Equal(ids, want) {
			t.Errorf("%s items = %q, want the five changed longest ago %q", section, ids, want)
		}
	}

	if report["approvals"]["waiting"] != 9.0 || report["todo"]["decisions"] != 9.0 {
		t.Errorf("the item limit changed the counts: %v", report)
	}

	// With more pages hep has not seen those changed longest ago.
	f.answers[approvalsRead] = strings.Replace(f.answers[approvalsRead], `"counts":{"mine":9}`,
		`"counts":{"mine":250},"next":"abc"`, 1)
	f.answers[todoRead] = strings.TrimSuffix(f.answers[todoRead], "}") + `,"next":50}`
	f.answers[activityRead] = `{"items":[{"item_id":"a"}],"next_cursor":"abc"}`

	report = f.overview()
	approvals, todo := report["approvals"], report["todo"]

	if approvals["waiting"] != 250.0 || approvals["more"] != false || approvals["items"] != nil ||
		todo["more"] != true || todo["items"] != nil || report["brain"]["changed_7d_more"] != true {
		t.Errorf("a report with more pages = %v", report)
	}
}

func TestOverviewProject(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.write("project/.git", "gitdir: elsewhere\n")
	f.write("project/deep/file", "")
	f.cwd = "project/deep"

	project := func(args ...string) any { return f.overview(args...)["brain"]["project"] }

	if got := project(); got != nil {
		t.Errorf("a checkout without .brain.yaml has the project %v", got)
	}

	f.write("project/.brain.yaml", "version: 1\nproject: Not A Slug\n")

	if got := project(); got != nil {
		t.Errorf("an invalid .brain.yaml gave the project %v", got)
	}

	f.write("project/.brain.yaml", "version: 1\nproject: hep-plugin\n")

	if got := object(project()); got["slug"] != "hep-plugin" || got["exists"] != true {
		t.Errorf("the checkout's project = %v", got)
	}

	delete(f.answers, projectRead)

	if got := object(project("--project", "hep-plugin")); got["exists"] != false {
		t.Errorf("a project Brain does not show = %v", got)
	}
}

func TestOverviewUsage(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	for _, args := range [][]string{
		{"--env", "staging"},
		{"--qa", "--env", "prod"},
		{"--project", "Not A Slug"},
		{"--project", ""},
		{"extra"},
		{"--unknown"},
	} {
		stdout, stderr, code := f.run("", append([]string{"overview"}, args...)...)
		if code != int(exit.Usage) || stdout != "" || stderr == "" {
			t.Errorf("overview %q = %d, %q, %q", args, code, stdout, stderr)
		}
	}

	if len(listOf(&f.received)) != 0 {
		t.Errorf("a usage error sent %q", listOf(&f.received))
	}
}

func TestOverviewText(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.status[todoRead] = http.StatusNotFound

	const want = `Acme QA · qa
Spending   today: hepos $2.50+
           month: hepos $45.60+
           at least 45% of your monthly budget
           60% of the shared weekly budget
           + at least this much
           https://app.llm.qa.hep.dev/?section=analytics&view=plans&workspace=` + acmeWorkspace + `
Approvals  2 waiting for you
           https://app.approvals.qa.hep.dev/proposals?queue=mine
Brain      128 entries · 4 need attention · 2 changed in 7d
           has project hep-plugin
           https://app.brain.qa.hep.dev/brain
Todo       not offered by the service yet
           https://app.todo.qa.hep.dev/inbox
Registry   2 skills and 1 subagent approved
           https://app.registry.qa.hep.dev/skills?state=approved
MCP        1 connected · 2 waiting for you
           https://app.mcp.qa.hep.dev/connections?workspace=` + acmeWorkspace + "\n"

	out := f.mustRun("", "overview", "--project", "hep-plugin")
	if out != want {
		t.Errorf("overview =\n%s\nwant\n%s", out, want)
	}

	for line := range strings.Lines(out) {
		if !strings.Contains(line, "https://") && utf8.RuneCountInString(strings.TrimSuffix(line, "\n")) > 60 {
			t.Errorf("%q is wider than 60 columns", line)
		}
	}
}

func TestOverviewInterrupted(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overview()

	ctx, interrupt := context.WithCancel(context.Background())
	f.ctx, f.hangs = ctx, map[string]bool{healthRead: true}
	f.onRequest = map[string]func(){healthRead: interrupt}

	stdout, _, code := f.run("", "overview", "--json")
	if code != int(exit.Interrupted) || stdout != "" {
		t.Errorf("an interrupted overview = %d, %q", code, stdout)
	}
}

// TestOverviewDuringAWorkspaceSwitch: the report stays about the workspace it
// started in, and what can no longer be read there did not sign anybody out.
func TestOverviewDuringAWorkspaceSwitch(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overview()

	// Brain refuses its stored token once another terminal has switched, so it
	// needs a new one.
	f.status[healthRead] = http.StatusUnauthorized
	f.onRequest = map[string]func(){healthRead: func() {
		if _, stderr, code := f.fixture.run("", "workspaces", "use", betaWorkspace); code != 0 {
			t.Errorf("workspaces use = %d, %q", code, stderr)
		}
	}}

	report := f.overview()
	onlyState(t, "brain", report["brain"], "unavailable")

	if report["workspace"]["id"] != acmeWorkspace {
		t.Errorf("the report names %v", report["workspace"])
	}
}

// blockStore makes the OS credential store take every read and never answer,
// as while it waits for the person to unlock it. asked runs at each read.
func (f *overviewFixture) blockStore(asked func()) {
	release := make(chan struct{})

	f.t.Cleanup(func() { close(release) })

	f.keyringDown = false
	f.onRingGet = func(string) {
		asked()
		<-release
	}
}

func TestOverviewStoreThatDoesNotAnswer(t *testing.T) {
	t.Parallel()

	ctx, interrupt := context.WithCancel(context.Background())
	defer interrupt()

	// The first run leaves its reader in the store, so the store is set up once.
	var interrupts atomic.Bool

	// Nothing of the production sign-in is in a file, so hep asks the store.
	f := newOverviewFixture(t)
	f.blockStore(func() {
		if interrupts.Load() {
			interrupt()
		}
	})
	f.overviewLimit = 200 * time.Millisecond

	report := f.overview("--env", "prod")
	for name := range overviewSections {
		onlyState(t, name, report[name], "unavailable")
	}

	f.ctx, f.overviewLimit = ctx, 8*time.Second

	interrupts.Store(true)

	if stdout, _, code := f.run("", "overview", "--env", "prod"); code != int(exit.Interrupted) || stdout != "" {
		t.Errorf("an interrupted overview = %d, %q", code, stdout)
	}
}

func TestOverviewStoreThatStopsAnswering(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overview()

	// Every token is in a file but Brain's.
	tokens, err := filepath.Glob(f.path(".local/state/hep/session/credentials/*-brain.secret"))
	if err != nil || len(tokens) != 1 {
		t.Fatalf("stored Brain tokens = %q, %v", tokens, err)
	}

	if err = os.Remove(tokens[0]); err != nil {
		t.Fatal(err)
	}

	f.blockStore(func() {})
	f.overviewLimit = 500 * time.Millisecond

	report := f.overview()
	onlyState(t, "brain", report["brain"], "unavailable")

	for _, name := range []string{"spending", "approvals", "todo"} {
		if report[name]["state"] != "ok" {
			t.Errorf("a stuck credential store made %s %v", name, report[name])
		}
	}
}

// signalWriter closes written at the first write.
type signalWriter struct {
	written chan struct{}
	done    atomic.Bool
}

func (w *signalWriter) Write(p []byte) (int, error) {
	if w.done.CompareAndSwap(false, true) {
		close(w.written)
	}

	return len(p), nil
}

// TestOverviewKeepsATokenRenewedTooLate: the report does not wait for a slow
// issuer, but hep does before it ends. Otherwise the renewed sign-in would be
// lost, and the next command would sign the person out.
func TestOverviewKeepsATokenRenewedTooLate(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.overviewLimit = 200 * time.Millisecond

	printed := &signalWriter{written: make(chan struct{})}
	f.stdout = printed

	before := f.issuer.refreshToken()
	hold := func() {
		select {
		case <-printed.written:
			// Longer than hep waits for a read that renews nothing.
			<-time.After(300 * time.Millisecond)
		case <-time.After(10 * time.Second):
			t.Error("the report waited for the issuer")
		}
	}
	f.issuer.onRefresh.Store(&hold)

	report := f.overview()
	for name := range overviewSections {
		onlyState(t, name, report[name], "unavailable")
	}

	// hep's process ends here: what is not stored now is lost.
	if renewed := f.issuer.refreshToken(); renewed == before || !strings.Contains(f.storedSignIn(), `"`+renewed+`"`) {
		t.Errorf("overview ended before it stored the renewed sign-in (%s, then %s)", before, renewed)
	}

	f.stdout, f.overviewLimit = nil, 20*time.Second
	f.issuer.onRefresh.Store(nil)

	for name, section := range f.overview() {
		if name != "workspace" && section["state"] != "ok" {
			t.Errorf("%s after a late renewal = %v", name, section)
		}
	}

	if f.issuer.reused.Load() != 0 || f.issuer.ended.Load() {
		t.Error("the renewed sign-in was lost")
	}
}

// storedSignIn is the sign-in's private file.
func (f *overviewFixture) storedSignIn() string {
	f.t.Helper()

	files, err := filepath.Glob(f.path(".local/state/hep/session/credentials/session-*.secret"))
	if err != nil {
		f.t.Fatal(err)
	}

	for _, file := range files {
		// The other files are access tokens.
		if body := f.read(strings.TrimPrefix(file, f.home+"/")); strings.Contains(body, `"refresh_token"`) {
			return body
		}
	}

	return ""
}

// TestOverviewLeavesNoReaderBehind does not run in parallel: it looks at the
// goroutines of the whole test binary.
//
//nolint:paralleltest // see above.
func TestOverviewLeavesNoReaderBehind(t *testing.T) {
	f := newOverviewFixture(t)
	f.overview()

	f.overviewLimit = 200 * time.Millisecond
	f.hangs = map[string]bool{
		spendingRead: true, approvalsRead: true, healthRead: true, activityRead: true, todoRead: true,
		skillsRead: true, agentsRead: true,
	}
	f.overview()

	stacks := make([]byte, 1<<20)
	if left := string(stacks[:runtime.Stack(stacks, true)]); strings.Contains(left, "overviewRun") {
		t.Errorf("overview left a reader behind:\n%s", left)
	}
}

// TestOverviewEverySection: the limits and the MCP servers are in one report,
// each from its own answer, in a fixed order and within 60 columns; and with
// every service hanging the report still comes in time.
func TestOverviewEverySection(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)
	f.answers[spendingRead] = usageCharged + `,"limits":` + toJSON(t, usageLimits()) + `}`

	out := f.mustRun("", "overview")
	from := 0

	for _, name := range []string{"Spending ", "Left ", "Approvals ", "Brain ", "Todo ", "Registry ", "MCP "} {
		at := strings.Index(out[from:], "\n"+name)
		if at < 0 {
			t.Fatalf("no %q after the sections before it:\n%s", name, out)
		}

		from += at + 1
	}

	for line := range strings.Lines(out) {
		if !strings.Contains(line, "https://") && utf8.RuneCountInString(strings.TrimSuffix(line, "\n")) > 60 {
			t.Errorf("%q is wider than 60 columns", line)
		}
	}

	// The one that hangs costs its own section only.
	f.overviewLimit = 300 * time.Millisecond
	f.hangs[serversRead] = true
	report := f.overview()
	onlyState(t, "mcp", report["mcp"], "unavailable")

	if len(list(report["spending"]["limits"])) != 3 {
		t.Errorf("a slow MCP cost the limits: %v", report["spending"])
	}

	f.hangs = map[string]bool{serversRead: false, spendingRead: true}
	report = f.overview()
	onlyState(t, "spending", report["spending"], "unavailable")

	if report["mcp"]["connected"] != 1.0 {
		t.Errorf("a slow Gateway cost MCP: %v", report["mcp"])
	}
}
