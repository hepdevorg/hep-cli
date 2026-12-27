package cli_test

import (
	"context"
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
)

const keyLinkID = "0d9f3f6e-5f0c-4c53-9d0a-0c6a3c1d8f11"

var (
	accountsKey = "hep_" + strings.Repeat("k", 88)
	// knownPermissions are the ones the fake Accounts has in its catalog.
	knownPermissions = []string{"gateway.read", "gateway.execute", "todo.read"}
)

// keyLinks is Accounts' POST /v1/key-requests: accountsKey is a key of Acme
// QA, and the sign-in's person is a member of the workspaces in member.
type keyLinks struct {
	*httptest.Server
	member atomic.Pointer[string]
	// status, code and retryAfter, when set, are the answer to an
	// authenticated request; a status without a code is a route that does not exist.
	status           int
	code, retryAfter string
	// staleTokens is how many sign-in tokens to refuse first.
	staleTokens atomic.Int64
	requests    atomic.Int64
	// permissions are those of the last created link.
	permissions atomic.Pointer[[]string]
}

func newKeyLinks(t *testing.T, f *fixture) *keyLinks {
	t.Helper()

	k := &keyLinks{}
	member := acmeWorkspace
	k.member.Store(&member)

	k.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		k.requests.Add(1)

		status, body := k.answer(f, r)
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", k.retryAfter)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)

		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(k.Close)

	f.accountsURL = k.URL

	return k
}

func (k *keyLinks) answer(f *fixture, r *http.Request) (status int, body string) {
	problem := func(status int, code string) (int, string) { return status, `{"code":"` + code + `"}` }

	if r.Method != http.MethodPost || r.URL.Path != "/v1/key-requests" || k.status != 0 && k.code == "" {
		return http.StatusNotFound, `{"type":"about:blank","title":"Not Found","status":404}`
	}

	auth := r.Header.Get("Authorization")
	key := auth == "Bearer "+accountsKey

	if !key && (!f.issuer.validAccess(auth, accountsAudience) || k.staleTokens.Add(-1) >= 0) {
		return problem(http.StatusUnauthorized, "invalid_token")
	}

	if k.status != 0 {
		return problem(k.status, k.code)
	}

	var request struct {
		Permissions []string `json:"permissions"`
		WorkspaceID string   `json:"workspace_id"`
	}

	data, err := io.ReadAll(r.Body)
	if err != nil || sonic.Unmarshal(data, &request) != nil || len(request.Permissions) == 0 ||
		slices.ContainsFunc(
			request.Permissions,
			func(id string) bool { return !slices.Contains(knownPermissions, id) },
		) {
		return problem(http.StatusBadRequest, "invalid_key_request")
	}

	if request.WorkspaceID != *k.member.Load() && (!key || request.WorkspaceID != "") {
		return problem(http.StatusNotFound, "workspace_not_found")
	}

	k.permissions.Store(&request.Permissions)

	return http.StatusCreated, `{"id":"` + keyLinkID + `","url":"https://app.accounts.qa.hep.dev/api-keys/new?request=` +
		keyLinkID + `","expires_at":"2026-12-27T14:05:00Z"}`
}

// newKeyLinkFixture is a signed-in hep, in a terminal, whose browser must stay shut.
func newKeyLinkFixture(t *testing.T) (*fixture, *keyLinks) {
	t.Helper()

	f := newFixture(t)
	f.login("--env", "qa")

	f.terminal = true
	f.openURL = func(context.Context, string) error {
		t.Error("hep key link opened a browser")

		return nil
	}

	return f, newKeyLinks(t, f)
}

func TestKeyLinkPrintsTheLinkOfWhoAsked(t *testing.T) {
	t.Parallel()

	const page = "https://app.accounts.qa.hep.dev/api-keys/new?request=" + keyLinkID

	for _, test := range []struct{ name, key, auth, asker string }{
		{"sign-in", "", "login", "your hep sign-in"},
		{"key", accountsKey, "key", "HEP_ACCOUNTS_API_KEY"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f, accounts := newKeyLinkFixture(t)
			if test.key != "" {
				f.env = map[string]string{"HEP_ACCOUNTS_API_KEY": test.key}
			}

			out := f.mustRun("", "key", "link", "gateway.read", "todo.read", "gateway.read")
			expires := time.Date(2026, 12, 27, 14, 5, 0, 0, time.UTC).Local().Format("2006-01-02 15:04:05 MST")

			if first, rest, _ := strings.Cut(out, "\n"); first != page || !strings.Contains(rest, expires) ||
				!strings.Contains(rest, test.asker) {
				t.Errorf("hep key link = %q", out)
			}

			if sent := accounts.permissions.Load(); sent == nil ||
				!slices.Equal(*sent, []string{"gateway.read", "todo.read"}) {
				t.Errorf("asked for %v", sent)
			}

			want := `{"env":"qa","auth":"` + test.auth + `","id":"` + keyLinkID + `","url":"` + page +
				`","expires_at":"2026-12-27T14:05:00Z"}` + "\n"
			if out = f.mustRun("", "key", "link", "todo.read", "--workspace", acmeWorkspace, "--json"); out != want {
				t.Errorf("--json = %q, want %q", out, want)
			}
		})
	}
}

// A cached token Accounts no longer takes must not end in "sign in again".
func TestKeyLinkRenewsARefusedToken(t *testing.T) {
	t.Parallel()

	f, accounts := newKeyLinkFixture(t)
	accounts.staleTokens.Store(1)
	f.mustRun("", "key", "link", "gateway.read")

	if n := accounts.requests.Load(); n != 2 {
		t.Errorf("%d requests, want the refused one and one more", n)
	}
}

func TestKeyLinkRefusals(t *testing.T) {
	t.Parallel()

	other := betaWorkspace

	for _, test := range []struct {
		name string
		key  string
		args []string
		// prepare changes the fixture before the command.
		prepare func(*fixture, *keyLinks)
		code    exit.Code
		want    []string
		// unsent: hep refuses without asking Accounts.
		unsent bool
	}{
		{name: "no permission", args: []string{}, code: exit.Usage, want: []string{"usage: hep key link"}, unsent: true},
		{
			name: "not an ID", args: []string{"todo.read", accountsKey}, code: exit.Usage,
			want: []string{"permission 2 is not a permission ID"}, unsent: true,
		},
		{
			name: "wildcard", args: []string{"todo.*"}, code: exit.Usage,
			want: []string{"permission 1 is not a permission ID"}, unsent: true,
		},
		{
			name: "unknown permission", args: []string{"todo.read", "todo.read", "todo.reed"}, code: exit.Usage,
			want: []string{"check number 3", `"problem":"invalid_key_request"`},
		},
		{
			name: "permission no key can have", args: []string{"approvals.approve"}, code: exit.Usage,
			want: []string{"a key cannot have it. The Create API key page"},
		},
		{
			name: "not signed in", prepare: func(f *fixture, _ *keyLinks) { f.mustRun("", "logout") }, code: exit.Auth,
			want: []string{"hep login --env qa"}, unsent: true,
		},
		{
			name: "sign-in ended", prepare: refuseLinks(http.StatusUnauthorized, "session_ended"), code: exit.Auth,
			want: []string{`"problem":"session_ended"`, `"next":"hep login --replace --env qa"`},
		},
		{
			name: "revoked key", key: "hep_" + strings.Repeat("z", 88), code: exit.Auth,
			want: []string{"HEP_ACCOUNTS_API_KEY", "unknown, expired or revoked"},
		},
		{name: "blank key", key: " ", code: exit.Auth, want: []string{"HEP_ACCOUNTS_API_KEY is not a hep_ key"}, unsent: true},
		{
			name: "runner key", key: accountsKey, prepare: refuseLinks(http.StatusForbidden, "credential_not_allowed"),
			code: exit.Auth, want: []string{"does not let the key", `"problem":"credential_not_allowed"`},
		},
		{
			name: "not a member", prepare: func(_ *fixture, k *keyLinks) { k.member.Store(&other) }, code: exit.NotFound,
			want: []string{"not a member of the selected workspace", "hep workspaces use <name-or-id> --env qa"},
		},
		{
			name: "sign-in in another workspace", args: []string{"todo.read", "--workspace", betaWorkspace},
			code: exit.WrongWorkspace, want: []string{"hep workspaces use " + betaWorkspace}, unsent: true,
		},
		{
			name: "key of another workspace", key: accountsKey, args: []string{"todo.read", "--workspace", betaWorkspace},
			code: exit.WrongWorkspace, want: []string{"for another workspace than --workspace"},
		},
		{
			name: "workspace by name", args: []string{"todo.read", "--workspace", "Beta"}, code: exit.Usage,
			want: []string{"--workspace takes a workspace ID"}, unsent: true,
		},
		{
			name: "archived", prepare: refuseLinks(http.StatusConflict, "workspace_archived"), code: exit.Blocked,
			want: []string{"archived"},
		},
		{
			name: "rate limited", prepare: refuseLinks(http.StatusTooManyRequests, "rate_limited"), code: exit.Blocked,
			want: []string{"try again in 42 s", `"retry_after_seconds":42`},
		},
		{
			name: "older Accounts", prepare: refuseLinks(http.StatusNotFound, ""), code: exit.Blocked,
			want: []string{"does not make key links yet", `"problem":"unsupported"`, "https://app.accounts.qa.hep.dev"},
		},
		{
			name: "outage", prepare: refuseLinks(http.StatusServiceUnavailable, "x"), code: exit.Failure,
			want: []string{"did not answer; try again"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f, accounts := newKeyLinkFixture(t)
			if test.key != "" {
				f.env = map[string]string{"HEP_ACCOUNTS_API_KEY": test.key}
			}

			if test.prepare != nil {
				test.prepare(f, accounts)
			}

			args := test.args
			if args == nil {
				args = []string{"todo.read"}
			}

			out, stderr, code := f.run("", append([]string{"key", "link", "--json"}, args...)...)
			if code != int(test.code) || out != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, out, stderr)
			}

			var document struct {
				Error struct{ Message string } `json:"error"`
			}

			if err := sonic.UnmarshalString(stderr, &document); err != nil {
				t.Fatalf("stderr %q: %v", stderr, err)
			}

			for _, want := range test.want {
				if !strings.Contains(document.Error.Message, want) && !strings.Contains(stderr, want) {
					t.Errorf("stderr %q lacks %q", stderr, want)
				}
			}

			if strings.Contains(stderr, accountsKey) || strings.Contains(stderr, "todo.reed") {
				t.Errorf("stderr repeats an argument or key: %q", stderr)
			}

			if sent := accounts.requests.Load() != 0; sent == test.unsent {
				t.Errorf("asked Accounts: %t", sent)
			}
		})
	}
}

// refuseLinks answers every authenticated request with status and code.
func refuseLinks(status int, code string) func(*fixture, *keyLinks) {
	return func(_ *fixture, k *keyLinks) { k.status, k.code, k.retryAfter = status, code, "42" }
}
