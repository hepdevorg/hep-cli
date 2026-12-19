package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	directory atomic.Pointer[string]
	refusal   atomic.Pointer[string]
	refusals  atomic.Int64
	reads     atomic.Int64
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

			claims, _ := claimsOf(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			list := strings.ReplaceAll(or(fake.directory.Load(), workspacesJSON), `"current":true`, `"current":false`)

			if claims.Workspace != "" {
				id := `"workspace_id":"` + claims.Workspace + `"`
				if start, rest, found := strings.Cut(list, id); found {
					list = start + id + strings.Replace(rest, `"current":false`, `"current":true`, 1)
				}
			}

			if _, err := io.WriteString(w, list); err != nil {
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
	f.accountsURL, f.accounts = fake.URL, fake

	return fake
}

// newWorkspacesFixture signs hep in to Acme QA, with Accounts listing the
// person's workspaces and a Chat API whose sign-in is for Acme QA.
func newWorkspacesFixture(t *testing.T) (f *fixture, chatCalls *atomic.Int64) {
	t.Helper()

	f = newFixture(t)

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

	// The login cannot name the workspace, so each test sees which command names it.
	refused := "invalid_token"
	f.accounts.refusal.Store(&refused)
	f.login("--env", "qa")
	f.accounts.refusal.Store(nil)

	return f, chatCalls
}

func TestWorkspaceSwitchKeepsIdentityAndInvalidatesTokens(t *testing.T) {
	f, _ := newWorkspacesFixture(t)
	args := []string{"gateway", "token", "--realm=qa.hep.dev", "--harness", "claude-code", "--auth", "login"}
	before := f.mustRun("", args...)
	refresh := f.issuer.refreshToken()
	old := f.session()

	for ref, want := range map[string]exit.Code{
		"Beta": exit.Usage, "nonexistent": exit.NotFound, "60000000-0000-4000-8000-0000000000ff": exit.NotFound,
	} {
		out, stderr, code := f.run("", "workspaces", "use", ref)
		if code != int(want) || !strings.Contains(f.session(), acmeWorkspace) || f.mustRun("", args...) != before {
			t.Fatalf("invalid selection changed the workspace or failed incorrectly: %d %s%s", code, out, stderr)
		}

		if ref == "Beta" && (!strings.Contains(stderr, betaWorkspace) || !strings.Contains(stderr, beta2Workspace)) {
			t.Fatal("ambiguous selection did not identify both choices")
		}
	}

	out := f.mustRun("", "workspaces", "use", "dELta", "--json")
	if !strings.Contains(out, deltaWorkspace) || !strings.Contains(out, "Delta") || f.session() == old ||
		f.issuer.refreshToken() != refresh || f.cachedToken("gateway") != "" || f.cachedToken("accounts") != "" {
		t.Fatal("switch lost the refresh family or retained a token from the old workspace")
	}

	after := f.mustRun("", args...)

	claims, ok := claimsOf(after)
	if !ok || claims.Workspace != deltaWorkspace || after == before ||
		!strings.Contains(f.session(), `"session_id":"ds_01"`) {
		t.Fatal("another command received a token for the wrong workspace")
	}

	list := f.mustRun("", "workspaces", "list")
	if !strings.Contains(list, "*  Delta") {
		t.Fatalf("the directory did not mark the selected workspace: %s", list)
	}

	f.mustRun("", "workspaces", "use", beta2Workspace)

	if !strings.Contains(f.session(), beta2Workspace) || f.issuer.redemptions.Load() != 1 ||
		f.issuer.revokes.Load() != 0 || f.pendingRevoke() != "" {
		t.Fatal("selecting by ID without products replaced the shared identity")
	}
}

func TestLoginWithNoMembershipCanSelectLater(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)
	empty := `{"workspaces":[]}`
	accounts.directory.Store(&empty)

	none := ""
	f.issuer.workspace.Store(&none)
	f.login()

	args := []string{"gateway", "token", "--realm=qa.hep.dev", "--harness", "claude-code", "--auth", "login"}
	if _, stderr, code := f.run("", args...); code != int(exit.Auth) || !strings.Contains(stderr, "workspaces use") ||
		f.issuer.refreshes.Load() != 0 {
		t.Fatalf("no selection must not mint a product: %d %s", code, stderr)
	}

	if _, stderr, code := f.run("", "chat", "device", "join", "--name", "Laptop"); code != int(exit.Auth) ||
		!strings.Contains(stderr, "hep workspaces use") || strings.Contains(stderr, "--replace") {
		t.Fatalf("named hepos Chat join without a selected workspace: %d %s", code, stderr)
	}

	if _, _, code := f.run("", "workspaces", "use", "Acme QA"); code != int(exit.NotFound) {
		t.Fatal("selected a workspace before joining")
	}

	accounts.directory.Store(nil)

	if _, stderr, code := f.run("", "chat", "status", "--workspace", "Acme QA"); code != int(exit.Auth) ||
		!strings.Contains(stderr, "No workspace selected") || !strings.Contains(stderr, "hep workspaces use") {
		t.Fatalf("named workspace without a selection: %d %s", code, stderr)
	}

	f.mustRun("", "workspaces", "use", "Acme QA")

	if claims, ok := claimsOf(f.mustRun("", args...)); !ok || claims.Workspace != acmeWorkspace ||
		f.issuer.redemptions.Load() != 1 {
		t.Fatal("new membership needed another approval or minted for another workspace")
	}
}

func TestWorkspaceLostMembershipDoesNotEndIdentityOrChooseFallback(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)
	f.login()

	remaining := `{"workspaces":[{"workspace_id":"` + deltaWorkspace + `","name":"Delta","products":[]}]}`
	accounts.directory.Store(&remaining)
	f.shift(time.Hour)

	none := ""
	f.issuer.wrongWorkspace.Store(&none)

	out := f.mustRun("", "workspaces", "list", "--json")
	if strings.Contains(out, `"current":true`) || !strings.Contains(out, deltaWorkspace) ||
		f.issuer.refreshForm.Load().Get("workspace_id") != acmeWorkspace {
		t.Fatal("the directory lost access or marked another workspace after membership loss")
	}

	f.issuer.wrongWorkspace.Store(nil)
	f.mustRun("", "workspaces", "use", "Delta")

	if !strings.Contains(f.session(), deltaWorkspace) || f.issuer.redemptions.Load() != 1 ||
		f.issuer.revokes.Load() != 0 {
		t.Fatal("could not select another workspace with the original identity")
	}
}

func TestMismatchedProductTokenCannotChangeWorkspace(t *testing.T) {
	f, _ := newWorkspacesFixture(t)
	wrong := deltaWorkspace
	f.issuer.wrongWorkspace.Store(&wrong)

	args := []string{"gateway", "token", "--realm=qa.hep.dev", "--harness", "claude-code", "--auth", "login"}
	if out, _, code := f.run("", args...); code == 0 || out != "" || f.cachedToken("gateway") != "" ||
		!strings.Contains(f.session(), acmeWorkspace) || !strings.Contains(f.session(), f.issuer.refreshToken()) {
		t.Fatal("wrong workspace token escaped, changed the selection or lost the rotated credential")
	}

	f.issuer.wrongWorkspace.Store(nil)

	if claims, ok := claimsOf(f.mustRun("", args...)); !ok || claims.Workspace != acmeWorkspace {
		t.Fatal("could not recover from a mismatched product token")
	}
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
		!strings.Contains(out, "hep workspaces use") {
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

func TestLoginNamesTheChosenWorkspace(t *testing.T) {
	f := newFixture(t)

	stdout, _ := f.login("--env", "qa")
	if !strings.Contains(stdout, "workspace Acme QA ("+acmeWorkspace+")") {
		t.Fatalf("a fresh sign-in did not name its workspace:\n%s", stdout)
	}

	if !slices.Equal(listOf(&f.issuer.resources), []string{accountsAudience}) {
		t.Fatalf("naming the workspace asked the issuer again: %q", listOf(&f.issuer.resources))
	}

	if out := f.mustRun("", "status"); !strings.Contains(out, "workspace Acme QA ("+acmeWorkspace+")") {
		t.Fatalf("later commands forgot the workspace's name:\n%s", out)
	}

	var report struct {
		WorkspaceName string `json:"workspace_name"`
	}

	if err := sonic.Unmarshal([]byte(f.mustRun("", "login", "--env", "qa", "--json")), &report); err != nil ||
		report.WorkspaceName != "Acme QA" {
		t.Fatalf("login --json workspace_name = %q (%v)", report.WorkspaceName, err)
	}
}

func TestLoginKeepsTheSignInWhenAccountsCannotNameTheWorkspace(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)
	refusal := "invalid_token"
	accounts.refusal.Store(&refusal)

	stdout, _ := f.login("--env", "qa")
	if !strings.Contains(stdout, "workspace "+acmeWorkspace+".") {
		t.Fatalf("login without a name did not fall back to the workspace ID:\n%s", stdout)
	}

	if !slices.Equal(listOf(&f.issuer.resources), []string{accountsAudience}) || f.issuer.ended.Load() ||
		!strings.Contains(f.session(), f.issuer.refreshToken()) {
		t.Fatalf("a refused name lookup minted again or ended the sign-in: %q", listOf(&f.issuer.resources))
	}
}

func TestWorkspacesListWithoutAccountsReadIsBlocked(t *testing.T) {
	f := newFixture(t)
	accounts := newFakeAccounts(t, f)
	f.login("--env", "qa")
	f.shift(time.Hour)
	f.issuer.refuse(accountsAudience)

	loginReads := accounts.reads.Load()

	for range 2 {
		out, stderr, code := f.run("", "workspaces", "list", "--env", "qa")
		if code != int(exit.Blocked) || !strings.Contains(stderr, "refused the account API") ||
			strings.Contains(stderr, "--replace") || accounts.reads.Load() != loginReads {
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
			!strings.Contains(stderr, "hep workspaces use") {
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
			!strings.Contains(stderr, "hep workspaces use") || strings.Contains(stderr, "--replace") ||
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

func TestChatDoesNotTrustRememberedNameWhenDirectoryUnavailable(t *testing.T) {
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
	if code != int(exit.Blocked) || accounts.reads.Load() != 2 || chatCalls.Load() != before {
		t.Fatalf("the remembered name authorized a command without a directory: %d: %s%s", code, out, stderr)
	}
}

func TestSigningOutOrInAgainForgetsTheAccountsToken(t *testing.T) {
	f, _ := newWorkspacesFixture(t)

	for _, step := range [][]string{{"login", "--env", "qa", "--replace"}, {"logout", "--env", "qa"}} {
		if out, stderr, code := f.run("", "workspaces", "list", "--env", "qa"); code != 0 ||
			f.cachedToken(gateway.AudienceAccounts) == "" {
			t.Fatalf("workspaces list cached no Accounts token = %d: %s%s", code, out, stderr)
		}

		old := f.cachedToken(gateway.AudienceAccounts)
		if out, stderr, code := f.run("", step...); code != 0 || f.cachedToken(gateway.AudienceAccounts) == old ||
			step[0] == "logout" && f.cachedToken(gateway.AudienceAccounts) != "" {
			t.Fatalf("hep %s kept the Accounts token = %d: %s%s", step[0], code, out, stderr)
		}
	}
}

func TestTheWorkspaceNameSurvivesOnlyASignInToTheSameWorkspace(t *testing.T) {
	f, _ := newWorkspacesFixture(t)

	if out, stderr, code := f.run("", "workspaces", "list", "--env", "qa"); code != 0 {
		t.Fatalf("workspaces list = %d: %s%s", code, out, stderr)
	}

	// Only the earlier sign-in can carry the name: Accounts cannot name it now.
	refused := "invalid_token"
	f.accounts.refusal.Store(&refused)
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
