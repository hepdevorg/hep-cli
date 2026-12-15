package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	personalWorkspace = "60000000-0000-4000-8000-000000000000"
	acmeWorkspace     = "60000000-0000-4000-8000-000000000001"
	betaWorkspace     = "60000000-0000-4000-8000-000000000002"
	beta2Workspace    = "60000000-0000-4000-8000-000000000003"
	deltaWorkspace    = "60000000-0000-4000-8000-000000000004"
)

// meProducts is the catalog with hepg, hepw, hepcr and brains on, or nothing on.
func meProducts(on bool) string {
	active := "false"
	if on {
		active = "true"
	}

	return `[{"product":"hepg","active":` + active + `},{"product":"hepw","active":` + active + `},` +
		`{"product":"hepcr","active":` + active + `},{"product":"hepy","active":false},` +
		`{"product":"brains","active":` + active + `}]`
}

// The person's workspaces as Accounts lists them: the personal one first,
// with no product on; two share a name but for its case.
var workspacesJSON = `{"workspaces":[` +
	`{"workspace_id":"` + personalWorkspace + `","name":"Ada","role":"owner","personal":true,"current":false,` +
	`"products":` + meProducts(false) + `},` +
	`{"workspace_id":"` + acmeWorkspace + `","name":"Acme QA","role":"owner","personal":false,"current":true,` +
	`"products":` + meProducts(true) + `},` +
	`{"workspace_id":"` + betaWorkspace + `","name":"Beta","role":"member","personal":false,"current":false,` +
	`"products":` + meProducts(false) + `},` +
	`{"workspace_id":"` + beta2Workspace + `","name":"beta","role":"admin","personal":false,"current":false,` +
	`"products":` + meProducts(false) + `},` +
	`{"workspace_id":"` + deltaWorkspace + `","name":"Delta","role":"member","personal":false,"current":false,` +
	`"products":[{"product":"hepy","active":true}]}]}`

// fakeAccounts is Accounts' account API as hep reads it: GET
// /v1/me/workspaces with the sign-in's hepaccount-api token.
type fakeAccounts struct {
	*httptest.Server
	// refusal, when set, is the problem code every read answers 401 with;
	// refusals counts the reads it refused.
	refusal  atomic.Pointer[string]
	refusals atomic.Int64
	reads    atomic.Int64
}

func newFakeAccounts(t *testing.T, f *fixture) *fakeAccounts {
	t.Helper()

	fake := &fakeAccounts{}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.reads.Add(1)

		code := "invalid_token"
		if refusal := fake.refusal.Load(); refusal != nil {
			code = *refusal
		} else if f.issuer.validAccess(r.Header.Get("Authorization"), accountsAudience) &&
			r.Method == http.MethodGet && r.URL.Path == "/v1/me/workspaces" {
			w.Header().Set("Content-Type", "application/json")

			if _, err := io.WriteString(w, workspacesJSON); err != nil {
				t.Error(err)
			}

			return
		}

		fake.refusals.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)

		if _, err := io.WriteString(w, `{"status":401,"code":"`+code+`"}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(fake.Close)
	f.accountsURL = fake.URL

	return fake
}

// newWorkspacesFixture signs hep in to Acme QA, with Accounts listing the
// person's workspaces and a Chat API whose sign-in is for Acme QA.
func newWorkspacesFixture(t *testing.T) (f *fixture, chatCalls *atomic.Int64) {
	t.Helper()

	f = newFixture(t)
	newFakeAccounts(t, f)

	workspace := acmeWorkspace
	f.issuer.workspace.Store(&workspace)

	chatCalls = &atomic.Int64{}
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatCalls.Add(1)

		if !f.issuer.validAccess(r.Header.Get("Authorization"), chatAudience) ||
			r.Method != http.MethodGet || r.URL.Path != "/v1/session" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, `{"workspace_id":"`+acmeWorkspace+
			`","workspace_name":"Acme QA","user_id":"`+issuerSubject+`","role":"owner"}`); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(chat.Close)
	f.chatURL = chat.URL

	f.login("--env", "qa")

	return f, chatCalls
}

func TestWorkspacesListNamesEveryWorkspaceOfThePerson(t *testing.T) {
	f, _ := newWorkspacesFixture(t)

	out, stderr, code := f.run("", "workspaces", "list", "--env", "qa")
	if code != 0 {
		t.Fatalf("workspaces list = %d: %s%s", code, out, stderr)
	}

	lines := strings.Split(out, "\n")
	if len(lines) < 6 || !strings.Contains(lines[1], "Ada") || !strings.HasSuffix(strings.TrimSpace(lines[1]), "-") ||
		!strings.HasPrefix(lines[2], "*") || !strings.Contains(lines[2], "Acme QA") ||
		!strings.Contains(lines[2], "owner") ||
		!strings.Contains(lines[2], "hepos Gateway, hepos Flows, hepos Code Review, hepos Brain") ||
		!strings.Contains(lines[5], "Delta") || !strings.Contains(lines[5], "hepos Chat") ||
		!strings.Contains(out, "hep login --env qa") {
		t.Fatalf("the list did not name every workspace, its products and the current one:\n%s", out)
	}

	if strings.Contains(out, acmeWorkspace) || strings.Contains(out, deltaWorkspace) {
		t.Fatalf("the person-facing list showed workspace IDs:\n%s", out)
	}

	out, stderr, code = f.run("", "workspaces", "list", "--env", "qa", "--json")
	if code != 0 {
		t.Fatalf("workspaces list --json = %d: %s%s", code, out, stderr)
	}

	var listed struct {
		Env        string `json:"env"`
		Workspaces []struct {
			ID       string   `json:"id"`
			Name     string   `json:"name"`
			Role     string   `json:"role"`
			Personal bool     `json:"personal"`
			Products []string `json:"products"`
			Current  bool     `json:"current"`
		} `json:"workspaces"`
	}

	if err := sonic.Unmarshal([]byte(out), &listed); err != nil || listed.Env != "qa" || len(listed.Workspaces) != 5 {
		t.Fatalf("unreadable JSON list: %s", out)
	}

	personal, acme, delta := listed.Workspaces[0], listed.Workspaces[1], listed.Workspaces[4]
	if personal.ID != personalWorkspace || !personal.Personal || personal.Current || len(personal.Products) != 0 ||
		acme.ID != acmeWorkspace || acme.Name != "Acme QA" || acme.Role != "owner" || !acme.Current ||
		strings.Join(acme.Products, ",") != "gateway,flows,hepcr,brain" ||
		delta.ID != deltaWorkspace || delta.Current || strings.Join(delta.Products, ",") != "chat" {
		t.Fatalf("the JSON list lost IDs, names, roles, products or the current mark: %s", out)
	}

	// The sign-in now knows its workspace's name.
	out, _, _ = f.run("", "status", "--env", "qa")
	if !strings.Contains(out, "workspace Acme QA ("+acmeWorkspace+")") {
		t.Fatalf("hep status did not name the workspace:\n%s", out)
	}
}

func TestWorkspacesListNeedsASignIn(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)

	out, stderr, code := f.run("", "workspaces", "list", "--env", "qa")
	if code != int(exit.Auth) || !strings.Contains(stderr, "run `hep login --env qa`") || accounts.reads.Load() != 0 {
		t.Fatalf("workspaces list without a sign-in = %d: %s%s", code, out, stderr)
	}
}

func TestWorkspacesListWithoutAccountsReadIsBlocked(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)
	f.issuer.refuse(accountsAudience)
	f.login("--env", "qa")

	for range 2 {
		out, stderr, code := f.run("", "workspaces", "list", "--env", "qa")
		if code != int(exit.Blocked) || !strings.Contains(stderr, "does not let hep list workspaces") ||
			!strings.Contains(stderr, "hep login --env qa") || accounts.reads.Load() != 0 {
			t.Fatalf("workspaces list without the account API's audience = %d: %s%s", code, out, stderr)
		}
	}

	// The refusal is not remembered: once Accounts lets hep read, it reads.
	f.issuer.refuse()

	if out, stderr, code := f.run(
		"",
		"workspaces",
		"list",
		"--env",
		"qa",
	); code != 0 ||
		!strings.Contains(out, "Delta") {
		t.Fatalf("workspaces list once Accounts allows it = %d: %s%s", code, out, stderr)
	}
}

func TestWorkspacesListMintsOnceMoreForARefusedTokenAndReportsAnEndedSignIn(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)
	f.login("--env", "qa")

	// A cached token Accounts refuses is replaced once, then reported.
	refused := "invalid_token"
	accounts.refusal.Store(&refused)

	out, stderr, code := f.run("", "workspaces", "list", "--env", "qa")
	if code != int(exit.Auth) || accounts.refusals.Load() != 2 ||
		!strings.Contains(stderr, "hep login --env qa --replace") {
		t.Fatalf("workspaces list with refused tokens = %d after %d reads: %s%s", code, accounts.refusals.Load(),
			out, stderr)
	}

	ended := "session_ended"
	accounts.refusal.Store(&ended)

	out, stderr, code = f.run("", "workspaces", "list", "--env", "qa")
	if code != int(exit.Auth) || !strings.Contains(stderr, "has ended") ||
		!strings.Contains(stderr, "hep login --env qa --replace") {
		t.Fatalf("workspaces list of an ended sign-in = %d: %s%s", code, out, stderr)
	}
}

func TestChatDefaultsToTheSignedInWorkspace(t *testing.T) {
	f, _ := newWorkspacesFixture(t)

	out, stderr, code := f.run("", "chat", "status", "--env", "qa")
	if code != 0 || !strings.Contains(out, "Acme QA ("+acmeWorkspace+")") {
		t.Fatalf("chat status without --workspace = %d: %s%s", code, out, stderr)
	}

	// Chat named the workspace: hep's sign-in shows it from now on.
	out, _, _ = f.run("", "status", "--env", "qa")
	if !strings.Contains(out, "workspace Acme QA ("+acmeWorkspace+")") {
		t.Fatalf("hep status did not name the workspace Chat named:\n%s", out)
	}
}

func TestChatResolvesWorkspaceNames(t *testing.T) {
	f, chatCalls := newWorkspacesFixture(t)

	t.Run("exact name, any case", func(t *testing.T) {
		out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", "acme qa", "--json")
		if code != 0 || !strings.Contains(out, `"workspace_id":"`+acmeWorkspace+`"`) {
			t.Fatalf("chat status --workspace 'acme qa' = %d: %s%s", code, out, stderr)
		}
	})

	t.Run("another workspace", func(t *testing.T) {
		out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", "Delta")
		if code != int(exit.Auth) || !strings.Contains(stderr, "is for Acme QA, not Delta") ||
			!strings.Contains(stderr, "--replace` and choose Delta in hepos Accounts") {
			t.Fatalf("chat status --workspace Delta = %d: %s%s", code, out, stderr)
		}
	})

	before := chatCalls.Load()

	t.Run("ambiguous", func(t *testing.T) {
		out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", "BETA")
		if code != int(exit.Usage) || !strings.Contains(stderr, "Beta (member, "+betaWorkspace+")") ||
			!strings.Contains(stderr, "beta (admin, "+beta2Workspace+")") || strings.Contains(stderr, "Delta") {
			t.Fatalf("an ambiguous name = %d: %s%s", code, out, stderr)
		}
	})

	t.Run("unknown", func(t *testing.T) {
		out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", "chat-secret-pasted")
		if code != int(exit.NotFound) || !strings.Contains(stderr, "hep workspaces list --env qa") ||
			strings.Contains(out+stderr, "chat-secret-pasted") {
			t.Fatalf("an unknown name = %d: %s%s", code, out, stderr)
		}
	})

	if chatCalls.Load() != before {
		t.Fatal("an unresolved workspace name reached Chat")
	}
}

// chatMints counts the token requests for hepos Chat's audience.
func chatMints(f *fixture) int {
	resources := f.issuer.resources.Load()
	if resources == nil {
		return 0
	}

	count := 0

	for _, resource := range *resources {
		if resource == chatAudience {
			count++
		}
	}

	return count
}

func TestChatRefusesAnotherWorkspaceBeforeMintingAndNamesBoth(t *testing.T) {
	// Chat is off in the signed-in workspace: the refusal must not be
	// "Chat is not part of hep's sign-in", which points at the wrong one.
	f := newFixture(t)
	newFakeAccounts(t, f)

	workspace := acmeWorkspace
	f.issuer.workspace.Store(&workspace)
	f.issuer.refuse(chatAudience)
	f.login("--env", "qa")

	before := chatMints(f)

	for _, ref := range []string{"Delta", "delta", deltaWorkspace, strings.ToUpper(deltaWorkspace)} {
		out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", ref)
		if code != int(exit.Auth) || !strings.Contains(stderr, "is for Acme QA, not Delta") ||
			!strings.Contains(stderr, "choose Delta in hepos Accounts") || strings.Contains(stderr, "not part of") ||
			strings.Contains(out+stderr, deltaWorkspace) || strings.Contains(out+stderr, acmeWorkspace) {
			t.Fatalf("chat status --workspace %s = %d: %s%s", ref, code, out, stderr)
		}
	}

	// An ID the person does not belong to is refused without echoing it.
	const stranger = "60000000-0000-4000-8000-0000000000ff"

	out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", stranger)
	if code != int(exit.NotFound) || strings.Contains(out+stderr, stranger) ||
		!strings.Contains(stderr, "hep workspaces list --env qa") {
		t.Fatalf("chat status --workspace <unknown ID> = %d: %s%s", code, out, stderr)
	}

	if chatMints(f) != before {
		t.Fatal("a command for another workspace minted a Chat token")
	}
}

func TestANamedChatJoinNamesTheSignInsWorkspaceAfterAFreshLogin(t *testing.T) {
	f, _ := newWorkspacesFixture(t)
	f.issuer.deny.Store(true)

	// Nothing has named the workspace since the login: Accounts does.
	out, stderr, code := f.run("", "chat", "device", "join", "--env", "qa", "--name", "Laptop")
	if code == 0 || !strings.Contains(stderr, "choose the workspace Acme QA in Accounts") ||
		strings.Contains(out+stderr, acmeWorkspace) {
		t.Fatalf("a named join after a fresh login = %d: %s%s", code, out, stderr)
	}
}

func TestANamedChatJoinForAnotherWorkspaceIDNamesIt(t *testing.T) {
	f, _ := newWorkspacesFixture(t)
	f.issuer.deny.Store(true)

	for ref, want := range map[string]string{
		deltaWorkspace:                         "choose the workspace Delta in Accounts",
		"60000000-0000-4000-8000-0000000000ff": "choose the workspace you named in Accounts",
	} {
		out, stderr, code := f.run("", "chat", "device", "join", "--env", "qa", "--name", "Laptop", "--workspace", ref)
		if code == 0 || !strings.Contains(stderr, want) || strings.Contains(out+stderr, ref) {
			t.Fatalf("a named join for %s = %d: %s%s", ref, code, out, stderr)
		}
	}
}

func TestChatFallsBackToTheRememberedNameOnlyWhenAccountsOffersNoList(t *testing.T) {
	f, chatCalls := newWorkspacesFixture(t)

	if out, stderr, code := f.run("", "workspaces", "list", "--env", "qa"); code != 0 {
		t.Fatalf("workspaces list = %d: %s%s", code, out, stderr)
	}

	accounts := newFakeAccounts(t, f)
	limited := "rate_limited"
	accounts.refusal.Store(&limited)

	before := chatCalls.Load()

	out, stderr, code := f.run("", "chat", "status", "--env", "qa", "--workspace", "acme qa")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "limiting") || chatCalls.Load() != before {
		t.Fatalf("a name while Accounts limits the listing = %d: %s%s", code, out, stderr)
	}

	// Accounts refuses the cached token and the issuer no longer grants the
	// account API's audience: the listing is not offered.
	invalid := "invalid_token"
	accounts.refusal.Store(&invalid)
	f.issuer.refuse(accountsAudience)

	out, stderr, code = f.run("", "chat", "status", "--env", "qa", "--workspace", "acme qa")
	if code != 0 || !strings.Contains(out, "Acme QA") || accounts.reads.Load() != 2 {
		t.Fatalf("the remembered name without Accounts' listing = %d: %s%s", code, out, stderr)
	}
}

func TestSigningOutOrInAgainForgetsTheAccountsToken(t *testing.T) {
	f, _ := newWorkspacesFixture(t)

	for _, step := range [][]string{{"login", "--env", "qa", "--replace"}, {"logout", "--env", "qa"}} {
		if out, stderr, code := f.run("", "workspaces", "list", "--env", "qa"); code != 0 ||
			f.cachedToken(gateway.AudienceAccounts) == "" {
			t.Fatalf("workspaces list cached no Accounts token = %d: %s%s", code, out, stderr)
		}

		if out, stderr, code := f.run("", step...); code != 0 || f.cachedToken(gateway.AudienceAccounts) != "" {
			t.Fatalf("hep %s kept the Accounts token = %d: %s%s", step[0], code, out, stderr)
		}
	}
}

func TestTheWorkspaceNameSurvivesOnlyASignInToTheSameWorkspace(t *testing.T) {
	f, _ := newWorkspacesFixture(t)

	if out, stderr, code := f.run("", "workspaces", "list", "--env", "qa"); code != 0 {
		t.Fatalf("workspaces list = %d: %s%s", code, out, stderr)
	}

	f.login("--env", "qa", "--replace")

	if out, _, _ := f.run(
		"",
		"status",
		"--env",
		"qa",
	); !strings.Contains(
		out,
		"workspace Acme QA ("+acmeWorkspace+")",
	) {
		t.Fatalf("a sign-in to the same workspace lost its name:\n%s", out)
	}

	other := deltaWorkspace
	f.issuer.workspace.Store(&other)
	f.login("--env", "qa", "--replace")

	if out, _, _ := f.run("", "status", "--env", "qa"); strings.Contains(out, "Acme QA") ||
		!strings.Contains(out, deltaWorkspace) {
		t.Fatalf("a sign-in to another workspace kept the old name:\n%s", out)
	}
}
