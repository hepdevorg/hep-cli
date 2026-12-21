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
	dreamModels = `{"data":[{"slug":"openai/gpt-5.5","display_name":"GPT-5.5"},` +
		`{"slug":"anthropic/claude-sonnet-4.5","display_name":"Claude Sonnet 4.5"}]}`
	dreamFee = `{"plan":{},"revision":1,"plan_name":"Standard BYOK",` +
		`"request_fee":{"amount_micros":2000,"currency":"USD"}}`
)

func dreamConnection(id, provider, last4, reason string) string {
	eligible, why := "true", "null"
	if reason != "" {
		eligible, why = "false", `"`+reason+`"`
	}

	return fmt.Sprintf(`{"id":%q,"provider":%q,"status":"active","revoked":false,"retired":false,"key_last4":%q,`+
		`"run_grant_eligible":%s,"ineligible_reason":%s}`, id, provider, last4, eligible, why)
}

var dreamOneOpenRouter = `{"data":[` + dreamConnection(dreamChatGPT, "openai", "", "subscription_not_allowed") +
	"," + dreamConnection(dreamOpenKey, "openrouter", "a1b2", "") + `]}`

// dreamFixture is a signed-in person at a terminal, with fake Brain, Gateway
// and Accounts servers counting every request they get.
type dreamFixture struct {
	*fixture

	connections, plan, credits, history atomic.Pointer[string]
	// run and create answer dream-run and grant creation: "ok", "drop" (no
	// answer), or a status and problem code such as "422 policy_paused".
	start, create atomic.Pointer[string]

	brain, gateway, accounts                    atomic.Int64
	runs, creates, lists, revokes               atomic.Int64
	runBody, createBody, listOperation, revoked atomic.Pointer[string]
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
	workspace, subject := acmeWorkspace, dreamPerson
	f.issuer.workspace.Store(&workspace)
	f.issuer.subject.Store(&subject)
	f.terminal = true

	setString(&d.connections, dreamOneOpenRouter)
	setString(&d.plan, dreamFee)
	setString(&d.credits, `{"exhausted":false}`)
	setString(&d.start, "ok")
	setString(&d.create, "ok")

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

		switch r.Method + " " + r.URL.Path {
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
			case dreamProblem(w, mode):
			default:
				fmt.Fprint(w, `{"queued":true}`)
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

		switch r.URL.Path {
		case dreamWorkspace + "/provider-connections":
			fmt.Fprint(w, loadString(&d.connections))
		case dreamWorkspace + "/provider-connections/" + dreamOpenKey + "/models",
			dreamWorkspace + "/provider-connections/" + dreamOpenKey2 + "/models":
			fmt.Fprint(w, dreamModels)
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

		switch path := strings.TrimPrefix(r.URL.Path, "/v1"); {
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

			if d.creates.Load() > 0 && loadString(&d.create) == "drop" {
				fmt.Fprint(w, `{"run_grants":[]}`)

				return
			}

			fmt.Fprint(w, `{"run_grants":[`+dreamGrant(dreamGrantID, "open", operation)+`]}`)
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

	if d.revokes.Load() != 0 || !strings.Contains(out, "Run started on your OpenRouter connection") ||
		!strings.Contains(out, "hep brain dream-stop "+operation) {
		t.Fatalf("queued run was withdrawn or not reported: %s", out)
	}
}

func TestBrainDreamRunOnOwnConnectionRefusesBeforeAnyCall(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		terminal bool
		key      bool
		args     []string
		want     exit.Code
	}{
		// Regression: an agent without a terminal could approve spending.
		{"no terminal", false, false, nil, exit.Blocked},
		// Regression: --yes would skip the per-run confirmation.
		{"yes flag", true, false, []string{"--yes"}, exit.Usage},
		// Regression: a scoped key could start a run on a person's connection.
		{"scoped key", true, true, nil, exit.Auth},
		{"workspace stdin mixed", true, false, []string{"--stdin"}, exit.Usage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			d.terminal = tc.terminal

			if tc.key {
				d.env["HEP_BRAIN_API_KEY"] = brainFixtureKey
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
			"null fee", `{"plan":{},"revision":1,"plan_name":"Tiered","request_fee":null}`, `{"exhausted":false}`,
			"until the fee is known",
		},
		{"older gateway", `{"plan":{},"revision":1}`, `{"exhausted":false}`, "until the fee is known"},
		{"no credits", dreamFee, `{"exhausted":true}`, "Workspace credits can't cover the request fee"},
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
		// A 5xx is no 4xx refusal: the permission stays and lapses unused.
		{"pilot stopped", "503 pilot_stopped", exit.Blocked, "lapses unused"},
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
			!strings.Contains(stderr, "Your permission is open and not used yet") {
			t.Fatalf("unknown start = %d, runs %d, lists %d: %s", code, d.runs.Load(), d.lists.Load(), stderr)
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
	_, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout")
	if code != int(exit.Auth) || d.revokes.Load() != 0 || !strings.Contains(stderr, "Only the person who started") {
		t.Fatalf("stop of another's run = %d: %s", code, stderr)
	}

	out, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID2, "--scope", "/projects/checkout")
	if code != 0 || d.revokes.Load() != 1 || loadString(&d.revoked) != dreamGrantID2 ||
		!strings.Contains(stderr, "Stop this run?") || !strings.Contains(out, "Run stopped") {
		t.Fatalf("stop = %d, revoked %q: %s%s", code, loadString(&d.revoked), out, stderr)
	}

	// Without a terminal, stopping needs --yes; it never asks Brain first.
	d.terminal = false

	if _, _, code = d.run("", "brain", "dream-stop", dreamRunID2, "--scope", "/projects/checkout"); code !=
		int(exit.Usage) {
		t.Fatalf("unconfirmed stop = %d", code)
	}
}

func TestBrainDreamHistoryShowsPayerAndOlderShapes(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	older := `{"run_id":"` + dreamRunID2 + `","status":"complete","uncovered":0,"applied":[{}],` +
		`"result":{"suggestions":[{}],"citations":[],"usage":{"calls":2,"output_tokens":900,"charge_micros":null}}}`
	page := `{"runs":[` + dreamHistoryItem(dreamRunID, dreamPerson, dreamGrantID, "running") + "," + older +
		`],"next":"` + dreamRunID2 + `"}`
	setString(&d.history, page)

	// Regression: history hid who paid, the cap, or showed an unknown charge as $0.
	out, stderr, code := d.run("", "brain", "dream-history", "--scope", "/projects/checkout")
	if code != 0 {
		t.Fatalf("history = %d: %s", code, stderr)
	}

	lines := strings.Split(out, "\n")
	if len(lines) < 3 {
		t.Fatalf("history table: %s", out)
	}

	personal, workspace := strings.Fields(lines[1]), lines[2]
	for _, want := range []string{"Running", "initiator", "you", "1 of 4", "4,096 of 16,384", "$0.002"} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("personal run lacks %q: %v", want, personal)
		}
	}

	for _, want := range []string{"Complete", "workspace model", "not yet known", "1 suggestion, 1 applied"} {
		if !strings.Contains(workspace, want) {
			t.Errorf("older run lacks %q: %s", want, workspace)
		}
	}

	if !strings.Contains(out, "hepos can't see that cost") || !strings.Contains(out, "--before "+dreamRunID2) {
		t.Fatalf("history lost the payer note or cursor: %s", out)
	}

	out, _, code = d.run("", "brain", "dream-history", "--scope", "/projects/checkout", "--json")
	if code != 0 || !strings.Contains(out, `"connection_label":"OpenRouter · key …a1b2"`) ||
		!strings.Contains(out, `"charge_micros":null`) || !strings.Contains(out, `"grant_id":"`+dreamGrantID+`"`) {
		t.Fatalf("--json dropped fields: %s", out)
	}
}
