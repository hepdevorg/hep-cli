package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// JWT payload: the initial selection and all subsequent product tokens name fixtureWorkspace.
	fixtureWorkspace       = "10000000-0000-4000-8000-000000000001"
	fixtureWorkspaceClaims = ".eyJ3aWQiOiIxMDAwMDAwMC0wMDAwLTQwMDAtODAwMC0wMDAwMDAwMDAwMDEifQ.sig"
	initialRefresh         = "fixture-initial-refresh"
	accountAccess          = "fixture-account" + fixtureWorkspaceClaims
	approvalsIssuer        = "https://id.qa.hep.dev"
	approvalsAPI           = "https://api.approvals.qa.hep.dev"
	approvalsAccounts      = "https://api.accounts.qa.hep.dev"
	approvalsDeviceCode    = "fixture-approvals-private-device-code"
	approvalsRefresh       = "fixture-approvals-private-refresh"
	approvalsAccess        = "fixture-approvals-private-access" + fixtureWorkspaceClaims
	approvalsRotated       = "fixture-approvals-rotated-refresh"
	approvalsNewAccess     = "fixture-approvals-rotated-access" + fixtureWorkspaceClaims
	approvalsReplacement   = "fixture-approvals-replacement-access" + fixtureWorkspaceClaims
)

type approvalsAuthFixture struct {
	// input is what the command reads from stdin.
	input string
	// stdin replaces input when the command has to stay after reading it.
	stdin       io.Reader
	t           *testing.T
	env         cli.Env
	now         time.Time
	api         func(*http.Request) *http.Response
	deviceURL   string
	redirect    string
	authorizes  int
	polls       int
	refreshes   int
	apiCalls    int
	revocations []string
}

func newApprovalsAuthFixture(t *testing.T, ring credentials.Keyring) *approvalsAuthFixture {
	t.Helper()

	f := &approvalsAuthFixture{
		t: t, now: time.Now(), deviceURL: approvalsIssuer + "/oauth/device_authorization",
	}
	home := t.TempDir()

	f.env = cli.Env{
		Source: config.Source{"HOME": home}, Keyring: ring, AccountHome: home,
		Approvals: &cli.ApprovalsHooks{HTTP: &http.Client{Transport: f}, Now: func() time.Time { return f.now }},
		Gateway: &cli.GatewayHooks{
			HTTP:  &http.Client{Transport: f},
			Now:   func() time.Time { return f.now },
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	}

	return f
}

func (f *approvalsAuthFixture) run(want exit.Code, args ...string) string {
	f.t.Helper()

	var stdout, stderr bytes.Buffer

	env := f.env
	// A command may write from several goroutines, as it can to a real stdout.
	from, to := io.Pipe()
	copied := make(chan error, 1)

	go func() {
		_, err := io.Copy(&stdout, from)
		copied <- err
	}()

	env.Stdin, env.Stdout, env.Stderr = strings.NewReader(f.input), to, &stderr
	if f.stdin != nil {
		env.Stdin = f.stdin
	}

	code := cli.Execute(f.t.Context(), &env, qaTestArgs(args))

	if err := errors.Join(to.Close(), <-copied); err != nil {
		f.t.Fatal(err)
	}

	output := stdout.String() + stderr.String()

	for _, secret := range []string{
		approvalsDeviceCode, approvalsRefresh, approvalsAccess, approvalsRotated, approvalsNewAccess,
		approvalsReplacement, approvalsKey, accountAccess, initialRefresh,
	} {
		if strings.Contains(output, secret) {
			f.t.Fatal("command disclosed a credential")
		}
	}

	if key := env.Source["HEP_APPROVALS_API_KEY"]; key != "" && strings.Contains(output, key) {
		f.t.Fatal("command disclosed an explicit key")
	}

	if code != int(want) {
		f.t.Fatalf("exit %d, want %d: %s", code, want, output)
	}

	return output
}

func (f *approvalsAuthFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() {
			if r.Body.Close() != nil {
				f.t.Error("could not close the request body")
			}
		}()
	}

	switch r.URL.Scheme + "://" + r.URL.Host {
	case approvalsAPI:
		f.apiCalls++
		if f.api == nil {
			f.t.Error("unexpected Approvals API call")

			return nil, errors.New("unexpected API request")
		}

		return f.api(r), nil
	case approvalsIssuer:
		return f.issuer(r)
	case approvalsAccounts:
		// Accounts cannot name the workspace at login: the sign-in still succeeds.
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody, Request: r}, nil
	default:
		f.t.Error("request left the fixed QA origins")

		return nil, errors.New("unexpected request origin")
	}
}

func (f *approvalsAuthFixture) issuer(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || r.URL.User != nil {
		f.t.Error("issuer received credentials outside its OAuth form")
	}

	if r.Method == http.MethodGet && r.URL.Path == "/.well-known/openid-configuration" {
		return approvalsAuthReply(http.StatusOK, `{"issuer":"`+approvalsIssuer+`",`+
			`"device_authorization_endpoint":"`+f.deviceURL+`",`+
			`"token_endpoint":"`+approvalsIssuer+`/oauth/token",`+
			`"revocation_endpoint":"`+approvalsIssuer+`/oauth/revoke"}`), nil
	}

	if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("client_id") != gateway.HepClient {
		f.t.Error("issuer request was not made by the shared hep client")

		return nil, errors.New("unexpected issuer request")
	}

	if r.URL.Path == "/oauth/device_authorization" && r.PostForm.Get("resource") != accountsAudience ||
		r.URL.Path == "/oauth/revoke" && r.PostForm.Has("resource") {
		f.t.Error("wrong device authorization or revocation resource")
	}

	switch r.URL.Path {
	case "/oauth/device_authorization":
		f.authorizes++
		if f.redirect != "" {
			response := approvalsAuthReply(http.StatusTemporaryRedirect, `{}`)
			response.Header.Set("Location", f.redirect)

			return response, nil
		}

		return approvalsAuthReply(http.StatusOK, `{"device_code":"`+approvalsDeviceCode+`","user_code":"APRV-4321",`+
			`"verification_uri":"`+approvalsIssuer+`/approve",`+
			`"verification_uri_complete":"`+approvalsIssuer+`/approve?device_code=`+approvalsDeviceCode+`",`+
			`"interval":1,"expires_in":600}`), nil
	case "/oauth/token":
		return f.token(r), nil
	case "/oauth/revoke":
		if r.PostForm.Get("token_type_hint") != "refresh_token" {
			f.t.Error("logout did not revoke a refresh token")
		}

		f.revocations = append(f.revocations, r.PostForm.Get("token"))

		return approvalsAuthReply(http.StatusOK, `{}`), nil
	default:
		f.t.Error("unexpected issuer route")

		return nil, errors.New("unexpected issuer route")
	}
}

func (f *approvalsAuthFixture) token(r *http.Request) *http.Response {
	access, refresh := approvalsAccess, approvalsRefresh

	switch r.PostForm.Get("grant_type") {
	case "urn:ietf:params:oauth:grant-type:device_code":
		if r.PostForm.Get("resource") != accountsAudience {
			return approvalsAuthReply(http.StatusBadRequest, `{"error":"invalid_target"}`)
		}

		f.polls++
		if r.PostForm.Get("device_code") != approvalsDeviceCode {
			f.t.Error("device redemption used the wrong code")
		}

		access, refresh = accountAccess, initialRefresh
		if f.authorizes > 1 {
			refresh = "replacement-refresh"
		}
	case "refresh_token":
		if !slices.Equal(r.PostForm["resource"], []string{approvalsAudience}) ||
			r.PostForm.Get("workspace_id") != fixtureWorkspace {
			f.t.Error("refresh did not name the selected workspace and only the Approvals audience")
		}

		f.refreshes++

		switch r.PostForm.Get("refresh_token") {
		case initialRefresh:
		case approvalsRefresh:
			access, refresh = approvalsNewAccess, approvalsRotated
		case "replacement-refresh":
			access, refresh = approvalsReplacement, "replacement-rotated"
		default:
			f.t.Error("refresh did not use the saved credential")
		}
	default:
		f.t.Error("unexpected token grant")
	}

	return approvalsAuthReply(http.StatusOK, `{"access_token":"`+access+`","refresh_token":"`+refresh+`",`+
		`"token_type":"Bearer","expires_in":300}`)
}

func approvalsAuthReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func expectApprovalsCredential(t *testing.T, r *http.Request, method, path, bearer string) {
	t.Helper()

	if r.Method != method || r.URL.Path != path ||
		!slices.Equal(r.Header.Values("Authorization"), []string{"Bearer " + bearer}) {
		t.Error("wrong Approvals API route, method or bearer credential")
	}

	if strings.Contains(r.URL.String(), bearer) || r.URL.User != nil {
		t.Error("Approvals credential was not confined to Authorization")
	}
}

func TestApprovalsProductAuthLifecycle(t *testing.T) {
	t.Parallel()

	ring := memRing{secrets: map[string]string{}}
	f := newApprovalsAuthFixture(t, ring)

	output := f.run(exit.OK, "login", "--env", "qa", "--json")
	if !strings.Contains(output, `"id":"approvals"`) || !strings.Contains(output, `"storage":"keyring"`) ||
		!strings.Contains(output, "APRV-4321") || f.authorizes != 1 || f.polls != 1 || f.apiCalls != 0 {
		t.Fatal("login did not complete the shared device grant in an Approvals-only workspace")
	}

	output = f.run(exit.Auth, "approvals", "status", proposalID, "--env", "prod")
	if !strings.Contains(output, "hep login --env prod") {
		t.Fatal("QA sign-in was not isolated from production")
	}

	revision := strings.Repeat("a", 64)
	f.api = func(r *http.Request) *http.Response {
		path := "/v1/proposals/" + proposalID + "/revisions/" + revision + "/wait"
		if f.apiCalls == 1 {
			expectApprovalsCredential(t, r, http.MethodGet, path, approvalsAccess)

			if f.refreshes != 1 {
				t.Error("wait did not mint its own access token")
			}

			f.now = f.now.Add(5 * time.Minute)

			return approvalsAuthReply(http.StatusOK, `{"verdict":"pending"}`)
		}

		expectApprovalsCredential(t, r, http.MethodGet, path, approvalsNewAccess)

		return approvalsAuthReply(http.StatusOK, `{"verdict":"pending","superseded":true}`)
	}
	f.run(exit.Rejected, "approvals", "wait", proposalID, "--revision", revision)

	if f.apiCalls != 2 || f.refreshes != 2 {
		t.Fatal("wait did not refresh between polls after expiry")
	}

	output = f.run(exit.OK, "logout", "--json")
	if !strings.Contains(output, `"signed_out":true`) || !slices.Equal(f.revocations, []string{approvalsRotated}) ||
		len(ring.secrets) != 0 {
		t.Fatal("logout did not revoke and remove the shared sign-in")
	}

	output = f.run(exit.Auth, "approvals", "status", proposalID)
	if !strings.Contains(output, "hep login --env qa") || f.apiCalls != 2 {
		t.Fatal("missing Approvals sign-in did not fail closed")
	}
}

func TestApprovalsProposeRefreshesBetweenUploads(t *testing.T) {
	t.Parallel()

	bundle := newApprovalsFixture(t)
	f := newApprovalsAuthFixture(t, memRing{secrets: map[string]string{}})
	f.run(exit.OK, "login")

	first, second := fixtureArtifacts["capture"], fixtureArtifacts["diff"]
	firstHash, secondHash := sum(first), sum(second)
	submit := "/v1/proposals/" + proposalID + "/revisions/" + bundle.revision()
	f.api = func(r *http.Request) *http.Response {
		switch f.apiCalls {
		case 1:
			expectApprovalsCredential(t, r, http.MethodPut, submit, approvalsAccess)

			return approvalsAuthReply(http.StatusConflict,
				`{"code":"missing_artifacts","missing":["`+firstHash+`","`+secondHash+`"]}`)
		case 2, 3:
			path, want, bearer := "/v1/blobs/"+firstHash, first, approvalsAccess
			if f.apiCalls == 3 {
				path, want, bearer = "/v1/blobs/"+secondHash, second, approvalsNewAccess
			}

			expectApprovalsCredential(t, r, http.MethodPut, path, bearer)

			if r.Body == nil {
				t.Error("upload did not carry an artifact")

				return approvalsAuthReply(http.StatusBadRequest, `{}`)
			}

			body, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(body, want) {
				t.Error("upload did not carry the expected artifact")
			}

			if f.apiCalls == 2 {
				f.now = f.now.Add(5 * time.Minute)
			}

			return approvalsAuthReply(http.StatusNoContent, "")
		case 4:
			expectApprovalsCredential(t, r, http.MethodPut, submit, approvalsNewAccess)

			return approvalsAuthReply(http.StatusCreated, `{"verdict":"pending"}`)
		default:
			t.Error("unexpected request after proposal submission")

			return approvalsAuthReply(http.StatusBadRequest, `{}`)
		}
	}
	f.run(exit.OK, "approvals", "propose", bundle.bundle)

	if f.apiCalls != 4 || f.refreshes != 2 {
		t.Fatal("proposal did not refresh once between its uploads")
	}
}

func TestApprovalsWaitDoesNotAdoptReplacementSignIn(t *testing.T) {
	t.Parallel()

	f := newApprovalsAuthFixture(t, memRing{secrets: map[string]string{}})
	f.run(exit.OK, "login")

	revision := strings.Repeat("a", 64)
	f.api = func(r *http.Request) *http.Response {
		if f.apiCalls == 1 {
			path := "/v1/proposals/" + proposalID + "/revisions/" + revision + "/wait"
			expectApprovalsCredential(t, r, http.MethodGet, path, approvalsAccess)
			f.run(exit.OK, "login", "--replace")

			return approvalsAuthReply(http.StatusOK, `{"verdict":"pending"}`)
		}

		expectApprovalsCredential(t, r, http.MethodGet, "/v1/proposals/"+proposalID, approvalsReplacement)

		return approvalsAuthReply(http.StatusOK, `{}`)
	}

	output := f.run(exit.Auth, "approvals", "wait", proposalID, "--revision", revision)
	if !strings.Contains(output, "Approvals sign-in changed") || f.apiCalls != 1 || f.refreshes != 1 ||
		!slices.Equal(f.revocations, []string{approvalsRefresh}) {
		t.Fatal("wait used a request or refresh from the replacement sign-in")
	}

	f.run(exit.OK, "approvals", "status", proposalID)
}

func TestApprovalsExplicitKeyDoesNotFallBack(t *testing.T) {
	t.Parallel()

	f := newApprovalsAuthFixture(t, memRing{secrets: map[string]string{}})
	f.run(exit.OK, "login")

	const (
		variable  = "HEP_APPROVALS_API_KEY"
		malformed = "fixture-invalid-secret"
	)

	for _, key := range []string{"", malformed} {
		f.env.Source[variable] = key

		output := f.run(exit.Auth, "approvals", "status", proposalID)
		if !strings.Contains(output, variable) || f.apiCalls != 0 {
			t.Fatal("an invalid explicit key was disclosed or fell back to sign-in")
		}
	}

	f.env.Source[variable] = " \t" + approvalsKey + "\r\n"
	f.api = func(r *http.Request) *http.Response {
		expectApprovalsCredential(t, r, http.MethodGet, "/v1/proposals/"+proposalID, approvalsKey)

		return approvalsAuthReply(http.StatusUnauthorized, `{"code":"unauthenticated","detail":"`+approvalsKey+`"}`)
	}
	f.run(exit.Auth, "approvals", "status", proposalID)

	if f.apiCalls != 1 || f.refreshes != 0 {
		t.Fatal("a refused explicit key fell back to sign-in")
	}

	delete(f.env.Source, variable)

	f.api = func(r *http.Request) *http.Response {
		expectApprovalsCredential(t, r, http.MethodPost, "/v1/proposals/"+proposalID+"/withdraw", approvalsAccess)

		return approvalsAuthReply(http.StatusUnauthorized,
			`{"code":"unauthenticated","detail":"Bearer `+approvalsAccess+`"}`)
	}
	f.run(exit.Auth, "approvals", "withdraw", proposalID)

	if f.apiCalls != 2 || f.refreshes != 1 {
		t.Fatal("a refused native token was refreshed or its mutation replayed")
	}
}

func TestApprovalsAuthDoesNotPrintReflectedCredential(t *testing.T) {
	t.Parallel()

	f := newApprovalsAuthFixture(t, memRing{secrets: map[string]string{}})
	f.run(exit.OK, "login")

	for _, reflection := range []string{approvalsAccess, `\u0066` + approvalsAccess[1:]} {
		f.api = func(r *http.Request) *http.Response {
			expectApprovalsCredential(t, r, http.MethodGet, "/v1/proposals/"+proposalID, approvalsAccess)

			return approvalsAuthReply(http.StatusOK, `{"title":"`+reflection+`"}`)
		}
		f.run(exit.Failure, "approvals", "status", proposalID, "--json")
	}
}

func TestApprovalsAuthRefusesRedirectsAndForeignEndpoints(t *testing.T) {
	t.Parallel()

	ring := memRing{secrets: map[string]string{}}
	f := newApprovalsAuthFixture(t, ring)
	f.deviceURL = "https://other.approvals.test/authorize?secret=" + approvalsDeviceCode
	f.run(exit.Failure, "login")

	if f.authorizes != 0 || f.polls != 0 || len(ring.secrets) != 0 {
		t.Fatal("foreign discovery endpoint did not fail closed")
	}

	f.deviceURL = approvalsIssuer + "/oauth/device_authorization"
	f.redirect = approvalsIssuer + "/elsewhere?secret=" + approvalsDeviceCode
	f.run(exit.Failure, "login")

	if f.authorizes != 1 || f.polls != 0 || len(ring.secrets) != 0 {
		t.Fatal("issuer redirect did not fail closed")
	}

	f.env.Source["HEP_APPROVALS_API_KEY"] = approvalsKey
	f.api = func(r *http.Request) *http.Response {
		expectApprovalsCredential(t, r, http.MethodGet, "/v1/proposals/"+proposalID, approvalsKey)

		response := approvalsAuthReply(http.StatusTemporaryRedirect, `{}`)
		response.Header.Set("Location", approvalsAPI+"/elsewhere?secret="+approvalsKey)

		return response
	}
	f.run(exit.Failure, "approvals", "status", proposalID)

	if f.apiCalls != 1 {
		t.Fatal("the Approvals API's redirect was followed")
	}
}
