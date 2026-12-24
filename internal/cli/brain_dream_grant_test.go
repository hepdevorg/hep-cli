package cli_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	dreamScopeID   = "70000000-0000-4000-8000-000000000001"
	dreamPerson    = "70000000-0000-4000-8000-000000000002"
	dreamOther     = "70000000-0000-4000-8000-000000000003"
	dreamOpenKey   = "70000000-0000-4000-8000-0000000000a1"
	dreamOpenKey2  = "70000000-0000-4000-8000-0000000000a2"
	dreamChatGPT   = "70000000-0000-4000-8000-0000000000a3"
	dreamGrantID   = "70000000-0000-7000-8000-0000000000b1"
	dreamGrantID2  = "70000000-0000-7000-8000-0000000000b2"
	dreamRunID     = "70000000-0000-7000-8000-0000000000c1"
	dreamRunID2    = "70000000-0000-7000-8000-0000000000c2"
	dreamWorkspace = "/workspaces/" + acmeWorkspace

	dreamPolicy = `{"scope":"/projects/checkout","version":3,"enabled":true,"paused":false,"model":"hep/virtual/x",` +
		`"roots":["https://docs.example.org/"],"schedule":{"frequency":"manual"},` +
		`"limits":{"budget_micros":1,"pages":4,"depth":3,"seconds":60,"calls":4},"call_output_tokens":4096,"gates":{}}`
	dreamScopes = `{"scopes":[{"id":"` + dreamScopeID + `","kind":"project","path":"/projects/checkout","revision":1}]}`
	dreamModels = `{"data":[{"slug":"openai/gpt-5.5","display_name":"GPT-5.5","run_grant_available":true},` +
		`{"slug":"anthropic/claude-sonnet-4.5","display_name":"Claude Sonnet 4.5","run_grant_available":true}]}`
	dreamNoLimit = "ChatGPT doesn't accept an output limit, so one call can use more than this. " +
		"Brain won't start another call after it."
	dreamFee = `{"plan":{},"revision":1,"plan_name":"Standard BYOK",` +
		`"request_fee":{"amount_micros":2000,"currency":"USD"}}`
	dreamFreeFee = `{"plan":{},"revision":1,"plan_name":"Standard BYOK",` +
		`"request_fee":{"amount_micros":0,"currency":"USD"}}`
)

func dreamConnection(id, provider, last4, reason string) string {
	eligible, why := "true", "null"
	if reason != "" {
		eligible, why = "false", `"`+reason+`"`
	}

	// A ChatGPT plan's backend accepts no output limit; every other provider receives it.
	enforced := provider != "openai"

	return fmt.Sprintf(`{"id":%q,"provider":%q,"status":"active","revoked":false,"retired":false,"key_last4":%q,`+
		`"run_grant_eligible":%s,"ineligible_reason":%s,"output_limit_enforced":%t}`, id, provider, last4,
		eligible, why, enforced)
}

var dreamOneOpenRouter = `{"data":[` + dreamConnection(dreamChatGPT, "openai", "", "subscription_not_allowed") +
	"," + dreamConnection(dreamOpenKey, "openrouter", "a1b2", "") + `]}`

// dreamFixture is a signed-in person at a terminal, with fake Brain, Gateway
// and Accounts servers counting every request they get.
type dreamFixture struct {
	*fixture

	connections, plan, credits, history, models atomic.Pointer[string]
	// run and create answer dream-run and grant creation: "ok", "drop" (no
	// answer), or a status and problem code such as "422 policy_paused".
	start, create atomic.Pointer[string]
	// stop answers dream-stop: a state (stopped, stopping, ended) or a status
	// and problem code such as "404 not_found", as a Brain without it answers.
	stop atomic.Pointer[string]
	// queue, estimate and series answer dream-queue, dream-estimate and
	// dream-series: JSON, or a status and problem code.
	queue, estimate, series, defaults atomic.Pointer[string]
	// listState, when set, is the state of the grant the listing answers,
	// even after a lost creation.
	listState atomic.Pointer[string]
	// list, when set to a status and problem code, answers the grant listing.
	list atomic.Pointer[string]
	// refuseBrain, once models are read, moves hep's and the issuer's clocks
	// past every cached token and makes the issuer refuse Brain tokens.
	refuseBrain atomic.Bool
	// before runs before the answer to a request.
	before map[string]func()
	later  atomic.Int64

	brain, gateway, accounts                              atomic.Int64
	runs, creates, lists, revokes, stops                  atomic.Int64
	runBody, createBody, listOperation, revoked, stopBody atomic.Pointer[string]
	estimateBody, seriesBody, defaultsBody                atomic.Pointer[string]
	// grantOperation is the operation of the grant a listing without an
	// operation filter answers.
	grantOperation atomic.Pointer[string]
	// estimateWithoutLimit is a Brain whose dream-estimate doesn't take
	// model_max_output_tokens; estimates counts its estimate requests.
	estimateWithoutLimit atomic.Bool
	estimates            atomic.Int64
}

func setString(p *atomic.Pointer[string], value string) { p.Store(&value) }

func loadString(p *atomic.Pointer[string]) string {
	if v := p.Load(); v != nil {
		return *v
	}

	return ""
}

func dreamProblem(w http.ResponseWriter, mode string) bool {
	status, code, found := strings.Cut(mode, " ")
	if !found {
		return false
	}

	n, err := strconv.Atoi(status)
	if err != nil {
		return false
	}

	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(n)
	fmt.Fprintf(w, `{"status":%d,"code":%q}`, n, code)

	return true
}

// drop ends the connection without an answer: the outcome is unknown.
func drop(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Fatal(err)
	}

	if err = conn.Close(); err != nil {
		t.Error(err)
	}
}

func newDreamFixture(t *testing.T) *dreamFixture {
	t.Helper()

	d := &dreamFixture{fixture: newFixture(t)}
	f := d.fixture
	f.now = func() time.Time { return time.Now().Add(time.Duration(d.later.Load())) }
	workspace, subject := acmeWorkspace, dreamPerson
	f.issuer.workspace.Store(&workspace)
	f.issuer.subject.Store(&subject)
	f.terminal = true

	setString(&d.connections, dreamOneOpenRouter)
	setString(&d.plan, dreamFee)
	setString(&d.credits, `{"exhausted":false,"unknown_charges":0}`)
	setString(&d.start, "ok")
	setString(&d.create, "ok")
	setString(&d.stop, "stopping")
	setString(&d.queue, dreamQueueAnswer)
	setString(&d.estimate, dreamEstimateAnswer)
	setString(&d.series, "404 not_found")

	brain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.brain.Add(1)

		if !f.issuer.validAccess(r.Header.Get("Authorization"), brainAudience) {
			t.Error("Brain call without the person's Brain token")
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		w.Header().Set("Content-Type", "application/json")

		if before := d.before[r.Method+" "+r.URL.Path]; before != nil {
			before()
		}

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/workspace":
			fmt.Fprint(w, `{"id":"`+acmeWorkspace+`"}`)
		case "POST /v1/dream-policy":
			fmt.Fprint(w, dreamPolicy)
		case "GET /v1/scopes":
			fmt.Fprint(w, dreamScopes)
		case "POST /v1/dream-history":
			fmt.Fprint(w, loadString(&d.history))
		case "POST /v1/dream-run":
			d.runs.Add(1)
			setString(&d.runBody, string(body))

			switch mode := loadString(&d.start); {
			case mode == "drop":
				drop(t, w)
			case mode == "replayed":
				fmt.Fprint(w, `{"queued":false}`)
			case mode == "series":
				fmt.Fprint(w, `{"queued":true,"series_id":"`+dreamSeriesID+`"}`)
			case dreamProblem(w, mode):
			default:
				fmt.Fprint(w, `{"queued":true}`)
			}
		case "POST /v1/dream-stop":
			d.stops.Add(1)
			setString(&d.stopBody, string(body))

			if mode := loadString(&d.stop); !dreamProblem(w, mode) {
				fmt.Fprintf(w, `{"state":%q}`, mode)
			}
		case "POST /v1/dream-queue", "POST /v1/dream-estimate", "POST /v1/dream-series", "POST /v1/dream-defaults":
			answer := map[string]*atomic.Pointer[string]{
				"/v1/dream-queue": &d.queue, "/v1/dream-estimate": &d.estimate, "/v1/dream-series": &d.series,
				"/v1/dream-defaults": &d.defaults,
			}[r.URL.Path]

			if r.URL.Path == "/v1/dream-defaults" {
				setString(&d.defaultsBody, string(body))
			}

			if r.URL.Path == "/v1/dream-estimate" {
				setString(&d.estimateBody, string(body))
				d.estimates.Add(1)

				// A Brain from before the field refuses the whole body.
				if d.estimateWithoutLimit.Load() && strings.Contains(string(body), "model_max_output_tokens") {
					dreamProblem(w, "400 invalid_request")

					return
				}
			}

			if r.URL.Path == "/v1/dream-series" {
				setString(&d.seriesBody, string(body))
			}

			if mode := loadString(answer); !dreamProblem(w, mode) {
				fmt.Fprint(w, mode)
			}
		default:
			t.Errorf("unexpected Brain request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(brain.Close)

	gatewayAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.gateway.Add(1)

		if !f.issuer.validAccess(r.Header.Get("Authorization"), byokAudience) {
			t.Error("Gateway call without the person's BYOK token")
		}

		w.Header().Set("Content-Type", "application/json")

		if before := d.before[r.Method+" "+r.URL.Path]; before != nil {
			before()
		}

		switch r.URL.Path {
		case dreamWorkspace + "/provider-connections":
			fmt.Fprint(w, loadString(&d.connections))
		case dreamWorkspace + "/provider-connections/" + dreamOpenKey + "/models",
			dreamWorkspace + "/provider-connections/" + dreamOpenKey2 + "/models":
			if d.refuseBrain.Load() {
				d.later.Store(int64(20 * time.Minute))
				f.issuer.offset.Store(int64(20 * time.Minute))
				f.issuer.refuse(brainAudience)
			}

			fmt.Fprint(w, or(d.models.Load(), dreamModels))
		case dreamWorkspace + "/byok-plan":
			fmt.Fprint(w, loadString(&d.plan))
		case dreamWorkspace + "/credits":
			fmt.Fprint(w, loadString(&d.credits))
		default:
			t.Errorf("unexpected Gateway request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gatewayAPI.Close)

	f.env = map[string]string{"HEP_BRAIN_API_URL": brain.URL, "HEP_GATEWAY_CONTROL_URL": gatewayAPI.URL}
	f.login()
	d.brain.Store(0)
	d.gateway.Store(0)

	accounts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.accounts.Add(1)

		// Accounts' run grant routes take only its own audience, never a product token.
		if !f.issuer.validAccess(r.Header.Get("Authorization"), accountsAudience) {
			t.Error("Accounts call without the person's hepaccount-api token")
			dreamProblem(w, "403 credential_not_allowed")

			return
		}

		if claims, _ := claimsOf(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")); claims.Workspace !=
			acmeWorkspace {
			t.Error("Accounts token does not name the workspace")
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		grants := dreamWorkspace + "/run-grants"

		w.Header().Set("Content-Type", "application/json")

		if before := d.before[r.Method+" "+r.URL.Path]; before != nil {
			before()
		}

		switch path := strings.TrimPrefix(r.URL.Path, "/v1"); {
		case r.Method == http.MethodGet && path == "/me/workspaces":
			fmt.Fprint(w, workspacesJSON)
		case r.Method == http.MethodPost && path == grants:
			d.creates.Add(1)
			setString(&d.createBody, string(body))

			switch mode := loadString(&d.create); {
			case mode == "drop":
				drop(t, w)
			case dreamProblem(w, mode):
			default:
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, dreamGrant(dreamGrantID, "open", ""))
			}
		case r.Method == http.MethodGet && path == grants:
			d.lists.Add(1)

			operation := r.URL.Query().Get("operation")
			setString(&d.listOperation, operation)

			if operation == "" {
				operation = loadString(&d.grantOperation)
			}

			if dreamProblem(w, loadString(&d.list)) {
				return
			}

			state := loadString(&d.listState)
			if state == "" && d.creates.Load() > 0 && loadString(&d.create) == "drop" {
				fmt.Fprint(w, `{"run_grants":[]}`)

				return
			}

			grant := dreamGrant(dreamGrantID, "open", operation)
			if state != "" {
				// state is raw JSON string content, so a test can send escapes.
				grant = strings.Replace(grant, `"state":"open"`, `"state":"`+state+`"`, 1)
			}

			fmt.Fprint(w, `{"run_grants":[`+grant+`]}`)
		case r.Method == http.MethodPost && strings.HasPrefix(path, grants+"/") && strings.HasSuffix(path, "/revoke"):
			d.revokes.Add(1)

			id := strings.TrimSuffix(strings.TrimPrefix(path, grants+"/"), "/revoke")
			setString(&d.revoked, id)
			fmt.Fprint(w, dreamGrant(id, "revoked", ""))
		default:
			t.Errorf("unexpected Accounts request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(accounts.Close)
	f.accountsURL = accounts.URL

	return d
}

// switchAt makes another terminal switch the workspace during the first such
// request; switched is how often it did.
func (d *dreamFixture) switchAt(request string) (switched *atomic.Int64) {
	switched = &atomic.Int64{}
	d.before = map[string]func(){request: func() {
		if switched.Add(1) > 1 {
			return
		}

		if _, stderr, code := d.run("", "workspaces", "use", betaWorkspace); code != 0 {
			d.t.Errorf("workspaces use = %d, %s", code, stderr)
		}
	}}

	return switched
}

// TestBrainDreamNotStartedAfterAWorkspaceSwitch: wherever the switch falls
// before the start request, hep says that nothing started, and why.
func TestBrainDreamNotStartedAfterAWorkspaceSwitch(t *testing.T) {
	t.Parallel()

	const grants = "POST /v1" + dreamWorkspace + "/run-grants"

	for name, tc := range map[string]struct {
		at      string
		revokes int64
	}{
		"before Gateway":        {at: "GET /v1/scopes"},
		"before the permission": {at: "GET " + dreamWorkspace + "/provider-connections/" + dreamOpenKey + "/models"},
		"before the start":      {at: grants, revokes: 1},
	} {
		for _, expected := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s expected=%t", name, expected), func(t *testing.T) {
				t.Parallel()

				d := newDreamFixture(t)
				switched := d.switchAt(tc.at)

				want, args := exit.Auth, []string(nil)
				if expected {
					want, args = exit.WrongWorkspace, []string{"--workspace", acmeWorkspace}
				}

				_, stderr, code := d.launch("2\n\n\nstart\n", args...)
				if code != int(want) || strings.Contains(stderr, "don't know") {
					t.Errorf("exit %d, want %d: %s", code, want, stderr)
				}

				if switched.Load() != 1 || d.runs.Load() != 0 || d.revokes.Load() != tc.revokes {
					t.Errorf("sent %d starts, withdrew %d permissions", d.runs.Load(), d.revokes.Load())
				}

				if tc.revokes == 1 && (!strings.Contains(stderr, "The run was not started: ") ||
					!strings.Contains(stderr, "Your permission was withdrawn; nothing was charged.")) {
					t.Errorf("stderr = %s", stderr)
				}
			})
		}
	}
}

// TestBrainDreamRefusedTokenIsNotAStart: Brain refuses the start's token, and
// the sign-in has left the workspace before hep can get another one.
func TestBrainDreamRefusedTokenIsNotAStart(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.start, "401 invalid_token")
	d.switchAt("POST /v1/dream-run")

	_, stderr, code := d.launch("2\n\n\nstart\n", "--workspace", acmeWorkspace)
	if code != int(exit.WrongWorkspace) || !strings.Contains(stderr, "The run was not started: ") ||
		d.runs.Load() != 1 || d.revokes.Load() != 1 {
		t.Errorf("exit %d after %d starts, %d withdrawals: %s", code, d.runs.Load(), d.revokes.Load(), stderr)
	}
}

// TestBrainDreamRunInAnotherWorkspaceSendsNothing: signed in to Acme with
// --workspace naming Beta, hep refuses before Brain, Gateway or Accounts hear
// of the run, so a grant can only be created in the named workspace.
func TestBrainDreamRunInAnotherWorkspaceSendsNothing(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)

	_, stderr, code := d.launch("2\n\n\nstart\n", "--workspace", betaWorkspace)
	if code != int(exit.WrongWorkspace) {
		t.Fatalf("exit %d: %s", code, stderr)
	}

	d.noCalls()
}

func TestBrainDreamStopAfterAWorkspaceSwitch(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.history, `{"runs":[`+dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running")+`]}`)
	d.switchAt("POST /v1/dream-history")

	_, stderr, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes",
		"--workspace", acmeWorkspace)
	if code != int(exit.WrongWorkspace) || d.revokes.Load() != 0 {
		t.Errorf("exit %d, %d withdrawals: %s", code, d.revokes.Load(), stderr)
	}
}

func dreamGrant(id, state, operation string) string {
	return fmt.Sprintf(`{"id":%q,"workspace_id":%q,"user_id":%q,"join_revision":1,"auth_time":"2026-12-21T10:00:00Z",`+
		`"product":"brains","acting_client":"brains-acting","operation":%q,"connection_id":%q,"model":"m",`+
		`"max_calls":4,"max_output_tokens":16384,"state":%q,"created_at":"2026-12-21T10:00:00Z",`+
		`"first_exchange_by":"2026-12-21T10:30:00Z","first_exchanged_at":null,"expires_at":"2026-12-22T10:00:00Z",`+
		`"revision":1}`, id, acmeWorkspace, dreamPerson, operation, dreamOpenKey, state)
}

func (d *dreamFixture) launch(stdin string, args ...string) (string, string, int) {
	d.t.Helper()

	return d.run(stdin, append([]string{"brain", "dream-run", "--scope", "/projects/checkout"}, args...)...)
}

func (d *dreamFixture) noCalls() {
	d.t.Helper()

	if d.brain.Load()+d.gateway.Load()+d.accounts.Load() != 0 {
		d.t.Fatal("a refused personal run still called Brain, Gateway or Accounts")
	}
}

func TestBrainDreamRunOnOwnConnectionGrantsThenStarts(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)

	// Model 2, default calls and tokens, then the typed confirmation.
	out, stderr, code := d.launch("2\n\n\nstart\n")
	if code != 0 {
		t.Fatalf("launch = %d: %s", code, stderr)
	}

	for _, want := range []string{
		"-  ChatGPT subscription (can't be chosen: subscriptions can't pay",
		"Using OpenRouter · key …a1b2, your only connection",
		"Billed to your OpenRouter account. hepos can't see that cost.",
		"$0.002 per call, charged to", "Up to $0.008 for this run.",
		"Up to 4 model calls and 16,384 output tokens",
		"Suggestions only", "24 hours", "within 30 minutes, it lapses unused",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("summary lacks %q:\n%s", want, stderr)
		}
	}

	var grant struct {
		Product, ActingClient, Operation, ConnectionID, Model string
		MaxCalls, MaxOutputTokens, ExpiresIn                  int64
	}
	if sonic.ConfigStd.UnmarshalFromString(strings.NewReplacer(`"acting_client"`, `"ActingClient"`,
		`"connection_id"`, `"ConnectionID"`, `"max_calls"`, `"MaxCalls"`, `"max_output_tokens"`,
		`"MaxOutputTokens"`, `"expires_in"`, `"ExpiresIn"`).Replace(loadString(&d.createBody)), &grant) != nil {
		t.Fatal("unreadable grant request")
	}

	scope, operation, _ := strings.Cut(strings.TrimPrefix(grant.Operation, "brain.dream:"), ":")
	if id, err := uuid.Parse(operation); scope != dreamScopeID || err != nil || id.Version() != 7 ||
		grant.Product != "brains" || grant.ActingClient != "brains-acting" || grant.ConnectionID != dreamOpenKey ||
		grant.Model != "anthropic/claude-sonnet-4.5" || grant.MaxCalls != 4 || grant.MaxOutputTokens != 16384 ||
		grant.ExpiresIn != 1800 {
		t.Fatalf("grant names the wrong run, connection, model, cap or window: %+v", grant)
	}

	want := `{"scope":"/projects/checkout","operation_id":"` + operation + `","grant":"` + dreamGrantID +
		`","provider":"OpenRouter","connection_label":"OpenRouter · key …a1b2"}`
	if loadString(&d.runBody) != want {
		t.Fatalf("dream-run lost the grant or operation: %s", loadString(&d.runBody))
	}

	if d.revokes.Load() != 0 || !strings.Contains(out, "Run started on your OpenRouter connection") {
		t.Fatalf("queued run was withdrawn or not reported: %s", out)
	}

	// Regression: the printed commands left out --env, so a QA run's stop went to prod.
	for _, want := range []string{
		"hep brain dream-stop " + operation + " --scope /projects/checkout --env qa",
		"hep brain dream-history --scope /projects/checkout --env qa",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("success text lacks %q: %s", want, out)
		}
	}
}

func TestBrainDreamRunReportsTheOperationNotARunID(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)

	// Regression: the operation ID was reported as run_id, which history stops matching once claimed.
	out, stderr, code := d.launch("1\n\n\nstart\n", "--json")

	var answer map[string]any
	if code != 0 || sonic.ConfigStd.UnmarshalFromString(out, &answer) != nil {
		t.Fatalf("launch = %d: %s%s", code, out, stderr)
	}

	operation, isText := answer["operation_id"].(string)
	if _, hasRunID := answer["run_id"]; hasRunID || !isText || operation == "" ||
		!strings.Contains(loadString(&d.runBody), `"operation_id":"`+operation+`"`) {
		t.Fatalf("dream-run --json = %s", out)
	}
}

func TestBrainDreamRunMintsBrainTokenBeforeTheGrant(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	d.refuseBrain.Store(true)

	// Regression: a Brain sign-in failure after the grant existed was reported
	// as an unknown outcome and left an unused grant.
	_, stderr, code := d.launch("1\n\n\nstart\n")
	if code != int(exit.Auth) || d.creates.Load() != 0 || d.runs.Load() != 0 || d.lists.Load() != 0 {
		t.Fatalf("refused Brain token = %d, creates %d, lists %d: %s", code, d.creates.Load(), d.lists.Load(),
			stderr)
	}
}

func TestBrainDreamRunOffersOnlyModelsAvailableToRunGrants(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.models, `{"data":[{"slug":"openai/gpt-5.5","display_name":"GPT-5.5","run_grant_available":false},`+
		`{"slug":"openai/o9","display_name":"o9"},`+
		`{"slug":"anthropic/claude-sonnet-4.5","display_name":"Claude Sonnet 4.5","run_grant_available":true}]}`)

	// Regression: a model Gateway can't resolve for a run grant was offered, and the run failed at its first call.
	_, stderr, code := d.launch("\n\nstart\n")
	// Regression: it said "the only model <connection> lists", though the connection lists three.
	if code != 0 || !strings.Contains(stderr, "Using anthropic/claude-sonnet-4.5, the only model on OpenRouter "+
		"· key …a1b2 that Brain runs can use.") ||
		!strings.Contains(loadString(&d.createBody), `"model":"anthropic/claude-sonnet-4.5"`) {
		t.Fatalf("launch = %d, grant %s: %s", code, loadString(&d.createBody), stderr)
	}

	_, stderr, code = d.launch("", "--model", "openai/gpt-5.5")
	if code != int(exit.Blocked) || d.creates.Load() != 1 || !strings.Contains(stderr, "isn't available") {
		t.Fatalf("unavailable --model = %d, creates %d: %s", code, d.creates.Load(), stderr)
	}
}

func TestBrainDreamRunOnAChatGPTPlanNeverCallsTheTokenCapALimit(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.connections, `{"data":[`+dreamConnection(dreamOpenKey, "openai", "", "")+`]}`)

	// Regression: the token cap read as a limit on each call, though ChatGPT accepts none,
	// and the payer copy spoke of provider credits instead of the plan's allowance.
	_, stderr, code := d.launch("1\n\n\nstart\n")
	if code != 0 {
		t.Fatalf("launch = %d: %s", code, stderr)
	}

	// At the choice, on the review and right before the typed confirmation, each time after the
	// token number its "more than this" refers to.
	review, confirmation, _ := strings.Cut(stderr, "Review your run")
	if strings.Count(review, dreamNoLimit) != 1 || strings.Count(confirmation, dreamNoLimit) != 2 ||
		!strings.Contains(review, "from 1 to 16,384.\n"+dreamNoLimit) ||
		!strings.HasSuffix(strings.TrimSpace(strings.Split(confirmation, `Type "start"`)[0]),
			"Brain starts no new call after 16,384 output tokens.\n"+dreamNoLimit) {
		t.Fatalf("the no-limit sentence is missing at the choice, review or confirmation:\n%s", stderr)
	}

	// Regression: the provider sent with dream-run read "ChatGPT subscription"; the console
	// decides who pays from it, so a subscription is exactly "ChatGPT" or "Claude".
	if !strings.Contains(loadString(&d.runBody), `"provider":"ChatGPT","connection_label":"ChatGPT subscription"`) {
		t.Fatalf("dream-run body: %s", loadString(&d.runBody))
	}

	// Regression: with --max-output-tokens the choice step said nothing.
	_, flagged, flaggedCode := d.launch("1\nstart\n", "--max-calls", "1", "--max-output-tokens", "4096")

	flaggedChoice, _, _ := strings.Cut(flagged, "Review your run")
	if flaggedCode != 0 ||
		!strings.Contains(flaggedChoice, "Brain starts no new call after 4,096 output tokens.\n"+dreamNoLimit) {
		t.Fatalf("flag-given cap step = %d:\n%s", flaggedCode, flagged)
	}

	// Regression: the help called the token total a maximum and said only a provider account pays.
	help, _, _ := d.run("", "brain", "dream-run", "--help")
	if !strings.Contains(help, "Output tokens after which no new call starts; some providers don't limit a "+
		"single call") || !strings.Contains(help, "ChatGPT plan or Claude subscription's allowance") {
		t.Fatalf("dream-run help: %s", help)
	}

	for _, wrong := range []string{"per call)", "model calls and", "Billed to your"} {
		if strings.Contains(stderr, wrong) {
			t.Errorf("subscription launch says %q:\n%s", wrong, stderr)
		}
	}

	for _, want := range []string{
		"Up to 4 model calls\n", "Brain starts no new call after 16,384 output tokens.",
		"Uses your ChatGPT subscription's allowance, not provider credits.",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("subscription launch lacks %q:\n%s", want, stderr)
		}
	}

	// An older Gateway that doesn't say whether the limit is enforced is treated as not enforcing it.
	setString(&d.connections, `{"data":[{"id":"`+dreamOpenKey+`","provider":"openrouter","status":"active",`+
		`"revoked":false,"retired":false,"key_last4":"a1b2","run_grant_eligible":true,"ineligible_reason":null}]}`)

	_, stderr, code = d.launch("1\n\n\nq\n")
	if code != 0 || !strings.Contains(stderr, "OpenRouter may not accept an output limit") ||
		strings.Contains(stderr, "model calls and") || !strings.Contains(stderr, "Billed to your OpenRouter account") {
		t.Fatalf("unknown enforcement = %d:\n%s", code, stderr)
	}
}

func TestByokJSONPassesRunGrantFieldsThrough(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.connections, `{"data":[`+dreamConnection(dreamChatGPT, "openai", "", "")+","+
		dreamConnection(dreamOpenKey, "openrouter", "a1b2", "renewal_pending")+`]}`)

	// Regression: hep byok --json dropped run_grant_eligible, ineligible_reason and output_limit_enforced.
	out, stderr, code := d.run("", "byok", "--json")
	if code != 0 {
		t.Fatalf("byok --json = %d: %s", code, stderr)
	}

	for _, want := range []string{
		`"run_grant_eligible":true,"ineligible_reason":null,"output_limit_enforced":false`,
		`"run_grant_eligible":false,"ineligible_reason":"renewal_pending","output_limit_enforced":true`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("byok --json lacks %s: %s", want, out)
		}
	}
}

func TestBrainDreamRunOnOwnConnectionRefusesBeforeAnyCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		terminal bool
		key      string
		args     []string
		want     exit.Code
	}{
		// Regression: an agent without a terminal could approve spending.
		{"no terminal", false, "", nil, exit.Blocked},
		// Regression: --yes would skip the per-run confirmation.
		{"yes flag", true, "", []string{"--yes"}, exit.Usage},
		// Regression: a scoped key, from the environment or stored with
		// `hep key store brain`, could start a run on a person's connection.
		{"environment key", true, "environment", nil, exit.Auth},
		{"stored key", true, "stored", nil, exit.Auth},
		{"workspace stdin mixed", true, "", []string{"--stdin"}, exit.Usage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			d.terminal = tc.terminal

			switch tc.key {
			case "environment":
				d.env["HEP_BRAIN_API_KEY"] = brainFixtureKey
			case "stored":
				d.terminal = false
				d.mustRun(brainFixtureKey, "key", "store", "brain", "--key-stdin")
				d.terminal = tc.terminal
			}

			if _, _, code := d.launch("start\n", tc.args...); code != int(tc.want) {
				t.Fatalf("exit %d, want %d", code, tc.want)
			}

			d.noCalls()
		})
	}

	d := newDreamFixture(t)
	d.env["HEP_BRAIN_API_KEY"] = brainFixtureKey

	// Regression: a key could withdraw a person's permission.
	if _, _, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout"); code !=
		int(exit.Auth) {
		t.Fatalf("dream-stop with a key = %d", code)
	}

	d.noCalls()
}

func TestBrainDreamRunIneligibleConnectionCannotBeChosen(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)

	// Regression: naming a subscription the Gateway refuses would create a grant.
	_, stderr, code := d.launch("", "--connection", dreamChatGPT)
	if code != int(exit.Blocked) || !strings.Contains(stderr, "subscriptions can't pay") || d.creates.Load() != 0 {
		t.Fatalf("ineligible --connection = %d: %s", code, stderr)
	}

	setString(&d.connections, `{"data":[`+dreamConnection(dreamChatGPT, "openai", "", "subscription_not_allowed")+
		","+dreamConnection(dreamOpenKey, "openrouter", "a1b2", "")+","+
		dreamConnection(dreamOpenKey2, "openrouter", "c3d4", "")+`]}`)

	// Three listed, two numbered: typing 3 never picks the subscription.
	_, stderr, code = d.launch("3\nq\n")
	if code != 0 || !strings.Contains(stderr, "Enter a number from 1 to 2.") || d.creates.Load() != 0 {
		t.Fatalf("interactive choice = %d: %s", code, stderr)
	}

	// A reason hep doesn't know, or none, is never eligible.
	setString(&d.connections, `{"data":[`+dreamConnection(dreamOpenKey2, "openrouter", "c3d4", "new_reason")+","+
		`{"id":"`+dreamOpenKey+`","provider":"openrouter","status":"active","revoked":false,"retired":false}]}`)

	_, stderr, code = d.launch("")
	if code != int(exit.Blocked) || strings.Count(stderr, "can't be chosen: Not available") != 2 ||
		d.creates.Load() != 0 {
		t.Fatalf("unknown eligibility = %d: %s", code, stderr)
	}
}

func TestBrainDreamRunBlocksOnUnknownFeeOrExhaustedCredits(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ name, plan, credits, want string }{
		// Regression: an unknown fee was shown as no fee.
		{
			"null fee", `{"plan":{},"revision":1,"plan_name":"Tiered","request_fee":null}`,
			`{"exhausted":false,"unknown_charges":0}`,
			"until the fee is known",
		},
		{
			"older gateway", `{"plan":{},"revision":1}`, `{"exhausted":false,"unknown_charges":0}`,
			"until the fee is known",
		},
		// Review of hep-cli#216: a fee without its amount was shown as $0.
		{
			"fee without amount", `{"plan":{},"revision":1,"plan_name":"Tiered","request_fee":{"currency":"USD"}}`,
			`{"exhausted":false,"unknown_charges":0}`, "until the fee is known",
		},
		{
			"no credits", dreamFee, `{"exhausted":true,"unknown_charges":0}`,
			"Workspace credits can't cover the request fee",
		},
		// Regression: a $0 plan skipped credits, though Gateway refuses every call while charges are unknown.
		{
			"unknown charges at no fee", dreamFreeFee, `{"exhausted":true,"unknown_charges":1}`,
			"charges hepos couldn't price",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			setString(&d.plan, tc.plan)
			setString(&d.credits, tc.credits)

			_, stderr, code := d.launch("2\n\n\nstart\n")
			if code != int(exit.Blocked) || !strings.Contains(stderr, tc.want) || d.accounts.Load() != 0 {
				t.Fatalf("launch = %d, created %d grants: %s", code, d.creates.Load(), stderr)
			}
		})
	}

	// A non-positive balance alone doesn't block a $0 fee: Gateway admits free calls.
	d := newDreamFixture(t)
	setString(&d.plan, dreamFreeFee)
	setString(&d.credits, `{"exhausted":true,"unknown_charges":0}`)

	if _, stderr, code := d.launch("2\n\n\nstart\n"); code != 0 || d.creates.Load() != 1 {
		t.Fatalf("free run on exhausted credits = %d: %s", code, stderr)
	}
}

func TestBrainDreamRunRefusalWithdrawsTheGrant(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.start, "422 policy_paused")

	// Regression: a refused start left an open permission on the connection.
	_, stderr, code := d.launch("1\n\n\nstart\n")
	if code != int(exit.Blocked) || d.revokes.Load() != 1 || loadString(&d.revoked) != dreamGrantID ||
		!strings.Contains(stderr, "Dreaming is paused") || !strings.Contains(stderr, "Your permission was withdrawn") {
		t.Fatalf("refused start = %d, revokes %d: %s", code, d.revokes.Load(), stderr)
	}
}

func TestBrainDreamRunKeepsTheGrantUnlessRefused(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, mode string
		want       exit.Code
		text       string
	}{
		// Regression: a replayed operation (queued false) is a queued run; revoking stopped it.
		{"replayed", "replayed", exit.OK, "Run started"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			setString(&d.start, tc.mode)

			out, stderr, code := d.launch("1\n\n\nstart\n")
			if code != int(tc.want) || d.revokes.Load() != 0 || d.runs.Load() != 1 ||
				!strings.Contains(out+stderr, tc.text) {
				t.Fatalf("start = %d, revokes %d: %s%s", code, d.revokes.Load(), out, stderr)
			}
		})
	}
}

// Owner decision: Brain refuses with 503 pilot_stopped before it queues
// anything, so the grant is withdrawn at once, for both kinds of run.
func TestBrainDreamRunStoppedBrainWithdrawsTheGrant(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{nil, {"--level", "medium"}} {
		d := newDreamFixture(t)
		setString(&d.series, `{"series":[]}`)
		setString(&d.start, "503 pilot_stopped")

		stdin := "1\n\n\nstart\n"
		if args != nil {
			stdin = "1\nstart\n"
		}

		_, stderr, code := d.launch(stdin, args...)
		if code != int(exit.Blocked) || d.revokes.Load() != 1 || loadString(&d.revoked) != dreamGrantID ||
			!strings.Contains(
				stderr,
				"hepos Brain is stopped",
			) || !strings.Contains(stderr, "permission was withdrawn") {
			t.Fatalf("%v: stopped Brain = %d, %d revokes: %s", args, code, d.revokes.Load(), stderr)
		}
	}
}

func TestBrainDreamRunFreshSignInIsNotRetried(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.create, "428 fresh_authentication_required")

	// Regression: a stale sign-in was retried or the run started without a grant.
	_, stderr, code := d.launch("1\n\n\nstart\n")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hep login --env qa --replace") ||
		d.creates.Load() != 1 || d.lists.Load() != 0 || d.runs.Load() != 0 {
		t.Fatalf("428 = %d, creates %d, runs %d: %s", code, d.creates.Load(), d.runs.Load(), stderr)
	}
}

func TestBrainDreamRunUnknownOutcomeLooksUpAndNeverResends(t *testing.T) {
	t.Parallel()

	t.Run("start", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.start, "drop")

		// Regression: a lost answer re-sent the start, or revoked a run that may be running.
		_, stderr, code := d.launch("1\n\n\nstart\n")

		operation := loadString(&d.listOperation)
		if code != int(exit.Failure) || d.runs.Load() != 1 || d.revokes.Load() != 0 || d.lists.Load() != 1 ||
			!strings.HasPrefix(operation, "brain.dream:"+dreamScopeID+":") ||
			!strings.Contains(stderr, "We don't know whether the run started") ||
			!strings.Contains(stderr, "Your permission is open and not used yet") ||
			!strings.Contains(stderr, "--scope /projects/checkout --env qa") {
			t.Fatalf("unknown start = %d, runs %d, lists %d: %s", code, d.runs.Load(), d.lists.Load(), stderr)
		}
	})

	t.Run("coded 5xx", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.start, "503 service_unavailable")

		// Regression: a 503 after a commit that may have succeeded was reported as "Nothing was started".
		_, stderr, code := d.launch("1\n\n\nstart\n")
		if code != int(exit.Failure) || d.runs.Load() != 1 || d.revokes.Load() != 0 || d.lists.Load() != 1 ||
			!strings.Contains(stderr, "We don't know whether the run started") ||
			strings.Contains(stderr, "Nothing was started") {
			t.Fatalf("coded 5xx = %d, runs %d, lists %d: %s", code, d.runs.Load(), d.lists.Load(), stderr)
		}
	})

	t.Run("grant state escaped", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.create, "drop")
		setString(&d.listState, `\u001b[2Jopen`)

		// Regression: Accounts' state string reached the terminal unescaped.
		_, stderr, code := d.launch("1\n\n\nstart\n")
		if code != int(exit.Failure) || strings.ContainsRune(stderr, '\x1b') || !strings.Contains(stderr, "[2Jopen") {
			t.Fatalf("state = %d: %q", code, stderr)
		}
	})

	t.Run("grant", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.create, "drop")

		// Regression: a lost grant answer created a second grant.
		_, stderr, code := d.launch("1\n\n\nstart\n")
		if code != int(exit.Failure) || d.creates.Load() != 1 || d.lists.Load() != 1 || d.runs.Load() != 0 ||
			!strings.Contains(stderr, "saved no permission for this run") {
			t.Fatalf("unknown grant = %d, creates %d, lists %d: %s", code, d.creates.Load(), d.lists.Load(), stderr)
		}
	})
}

func dreamHistoryItem(run, initiator, grant, outcome string) string {
	return fmt.Sprintf(`{"run_id":%q,"operation_id":%q,"started_at":"2026-12-21T10:00:00Z","status":%q,`+
		`"outcome":%q,"kind":"personal","initiator":{"id":%q},"provider":"OpenRouter",`+
		`"connection_label":"OpenRouter · key …a1b2","grant_id":%q,"model":"anthropic/claude-sonnet-4.5",`+
		`"cap":{"calls":4,"output_tokens":16384},"used":{"calls":1,"output_tokens":4096},`+
		`"workspace_charge":{"amount_micros":2000,"currency":"USD"},"uncovered":0,"applied":[],`+
		`"result":{"suggestions":[],"citations":[],"usage":{"calls":1,"pages":1,"bytes":1,"input_tokens":1,`+
		`"output_tokens":4096,"cost_micros":null,"charge_micros":2000}}}`, run, run, outcome, outcome, initiator, grant)
}

func TestBrainDreamStopWithdrawsOnlyTheInitiatorsGrant(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.history, `{"runs":[`+dreamHistoryItem(dreamRunID, dreamOther, dreamGrantID, "running")+","+
		dreamHistoryItem(dreamRunID2, dreamPerson, dreamGrantID2, "running")+`]}`)

	// Regression: stop revoked another admin's grant, or a different run's.
	_, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout",
		"--withdraw")
	if code != int(exit.Auth) || d.revokes.Load() != 0 || !strings.Contains(stderr, "Only the person who started") {
		t.Fatalf("stop of another's run = %d: %s", code, stderr)
	}

	out, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID2, "--scope", "/projects/checkout",
		"--withdraw")
	if code != 0 || d.revokes.Load() != 1 || loadString(&d.revoked) != dreamGrantID2 || d.stops.Load() != 0 ||
		!strings.Contains(stderr, "Stop this run?") || !strings.Contains(stderr, "publishes nothing more") ||
		!strings.Contains(out, "Run stopped") {
		t.Fatalf("stop = %d, revoked %q: %s%s", code, loadString(&d.revoked), out, stderr)
	}

	// Without a terminal, stopping needs --yes; it never asks Brain first.
	d.terminal = false

	if _, _, code = d.run("", "brain", "dream-stop", dreamRunID2, "--scope", "/projects/checkout"); code !=
		int(exit.Usage) {
		t.Fatalf("unconfirmed stop = %d", code)
	}
}

// brains#86: stopping a run makes no further call and keeps what the calls
// already sent were paid for (the owner's decision); it no longer withdraws
// the permission, which would publish nothing.
func TestBrainDreamStopKeepsWhatWasPaidFor(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ state, want string }{
		{"stopping", "the call in flight is already paid for"},
		{"stopped", "Run stopped. Brain makes no further calls; what its calls published stays."},
		{"ended", "already ended"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			setString(&d.history, `{"runs":[`+dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running")+`]}`)
			setString(&d.stop, tc.state)

			out, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout")
			if code != 0 || d.stops.Load() != 1 || d.revokes.Load() != 0 ||
				loadString(&d.stopBody) != `{"operation_id":"`+dreamRunID+`"}` ||
				!strings.Contains(stderr, "A call already sent is paid for") || !strings.Contains(out, tc.want) {
				t.Fatalf("stop = %d, %d stops, %d revokes, body %s: %s%s", code, d.stops.Load(), d.revokes.Load(),
					loadString(&d.stopBody), out, stderr)
			}
		})
	}

	d := newDreamFixture(t)
	setString(&d.history, `{"runs":[`+dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running")+`]}`)

	// Review of hep-cli#215: scripts kept grant_id, and stopping isn't stopped yet.
	out, _, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes", "--json")
	if code != 0 || !strings.Contains(out, `"stopped":false`) || !strings.Contains(out, `"state":"stopping"`) ||
		!strings.Contains(out, `"grant_id":"`+dreamGrantID+`"`) {
		t.Fatalf("--json = %d: %s", code, out)
	}

	// A call of a run of several calls ended; the run goes on, so Brain is asked.
	d = newDreamFixture(t)
	setString(&d.history, `{"runs":[`+strings.Replace(dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID,
		"complete"), `"kind"`, `"series_id":"`+dreamRunID2+`","kind"`, 1)+`]}`)

	out, stderr, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes")
	if code != 0 || d.stops.Load() != 1 || strings.Contains(out, "already ended") || !strings.Contains(out,
		"Stopping.") {
		t.Fatalf("series call = %d, %d stops: %s%s", code, d.stops.Load(), out, stderr)
	}
}

func TestBrainDreamStopRefusals(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, answer, want string
		code               exit.Code
	}{
		{"person token", "403 person_token_required", "can't start or stop them", exit.Auth},
		{"other refusal", "403 forbidden", "Brain refused access", exit.Auth},
		{"pilot stopped", "503 pilot_stopped", "hepos Brain is stopped", exit.Blocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			d.terminal = false
			setString(&d.history, `{"runs":[`+dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running")+`]}`)
			setString(&d.stop, tc.answer)

			_, stderr, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes")
			if code != int(tc.code) || d.revokes.Load() != 0 || !strings.Contains(stderr, tc.want) ||
				(tc.code == exit.Blocked) != strings.Contains(stderr, "--withdraw") {
				t.Fatalf("%s = %d, %d revokes: %s", tc.answer, code, d.revokes.Load(), stderr)
			}
		})
	}
}

// A Brain without dream-stop: hep says so and offers withdrawing, never
// withdrawing unasked.
func TestBrainDreamStopOnABrainWithoutIt(t *testing.T) {
	t.Parallel()

	newStop := func() *dreamFixture {
		d := newDreamFixture(t)
		setString(&d.history, `{"runs":[`+dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running")+`]}`)
		setString(&d.stop, "404 not_found")

		return d
	}

	// A script: --yes agrees to stopping, not to withdrawing.
	d := newStop()
	d.terminal = false

	_, stderr, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes")
	if code != int(exit.Blocked) || d.revokes.Load() != 0 || !strings.Contains(stderr, "can't stop a run") ||
		!strings.Contains(stderr, "--withdraw") || !strings.Contains(stderr, "nothing was stopped") {
		t.Fatalf("script = %d, %d revokes: %s", code, d.revokes.Load(), stderr)
	}

	// A person declines, then accepts.
	d = newStop()

	if _, stderr, code = d.run("y\nn\n", "brain", "dream-stop", dreamRunID, "--scope",
		"/projects/checkout"); code != 0 || d.revokes.Load() != 0 || !strings.Contains(stderr,
		"Withdraw your permission for this run instead?") {
		t.Fatalf("declined = %d, %d revokes: %s", code, d.revokes.Load(), stderr)
	}

	out, stderr, code := d.run("y\ny\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout")
	if code != 0 || d.revokes.Load() != 1 || loadString(&d.revoked) != dreamGrantID ||
		!strings.Contains(out, "permission for it is withdrawn") {
		t.Fatalf("accepted = %d, %d revokes: %s%s", code, d.revokes.Load(), out, stderr)
	}
}

func TestBrainDreamStopFindsAFinishedRunByItsGrant(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	// A claimed run has its own run ID; this history has no operation_id on it.
	finished := strings.Replace(dreamHistoryItem(dreamRunID2, dreamPerson, dreamGrantID, "complete"),
		`"operation_id":"`+dreamRunID2+`",`, "", 1)
	setString(&d.history, `{"runs":[`+finished+`]}`)

	// Regression: stopping by the printed operation ID after the run finished said "no run".
	out, stderr, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes")
	if code != 0 || d.revokes.Load() != 0 || !strings.Contains(out, "already ended") ||
		loadString(&d.listOperation) != "brain.dream:"+dreamScopeID+":"+dreamRunID {
		t.Fatalf("stop of a finished run = %d, revokes %d, listed %q: %s%s", code, d.revokes.Load(),
			loadString(&d.listOperation), out, stderr)
	}
}

func TestBrainDreamStopOfARunHistoryDoesNotListYet(t *testing.T) {
	t.Parallel()

	t.Run("confirmation", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.history, `{"runs":[]}`)

		// Regression: the confirmation read "started - on -" for a run known only by its grant.
		_, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout",
			"--withdraw")
		if code != 0 || d.revokes.Load() != 1 || strings.Contains(stderr, "started -") ||
			!strings.Contains(stderr, "Stop this run? /projects/checkout · operation "+dreamRunID) {
			t.Fatalf("stop without a history row = %d, revokes %d: %s", code, d.revokes.Load(), stderr)
		}
	})

	// Review of hep-cli#215: a run Brain may never have received answers 404
	// from a Brain that can stop runs; that is no older Brain.
	t.Run("stop", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.history, `{"runs":[]}`)

		out, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout")
		if code != 0 || d.stops.Load() != 0 || d.revokes.Load() != 1 || strings.Contains(stderr, "can't stop a run") ||
			!strings.Contains(stderr, "may never have received it") ||
			!strings.Contains(stderr, "Withdraw your permission for this run instead?") ||
			!strings.Contains(out, "permission for it is withdrawn") {
			t.Fatalf("stop without a history row = %d, %d stops, %d revokes: %s%s", code, d.stops.Load(),
				d.revokes.Load(), out, stderr)
		}
	})

	t.Run("sign-in refused", func(t *testing.T) {
		t.Parallel()

		d := newDreamFixture(t)
		setString(&d.history, `{"runs":[]}`)
		setString(&d.list, "401 invalid_token")

		// Regression: an expired sign-in at the grant listing said "try again" instead of how to sign in.
		_, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout")
		if code != int(exit.Auth) || !strings.Contains(stderr, "hep login --env qa --replace") {
			t.Fatalf("stop with a refused sign-in = %d: %s", code, stderr)
		}
	})
}

func TestBrainDreamHistoryPassesNewFieldsAndOlderShapes(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	unknownCharge := strings.Replace(dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running"),
		`{"amount_micros":2000,"currency":"USD"}`, "null", 1)
	older := `{"run_id":"` + dreamRunID2 + `","status":"complete","uncovered":0,"applied":[{}],` +
		`"result":{"suggestions":[{}],"citations":[],"usage":{"calls":2,"output_tokens":900,"charge_micros":null}}}`
	page := `{"runs":[` + unknownCharge + "," + older + `],"next":"` + dreamRunID2 + `"}`
	setString(&d.history, page)

	// Regression: history dropped the payer, cap, initiator or a null charge, refused the older
	// shape, or stopped being JSON that scripts page with --before "$next".
	for _, args := range [][]string{nil, {"--json"}} {
		out, stderr, code := d.run("", append([]string{"brain", "dream-history", "--scope", "/projects/checkout"},
			args...)...)
		if code != 0 || strings.TrimSpace(out) != page {
			t.Fatalf("history %v = %d, %s%s", args, code, out, stderr)
		}
	}
}
