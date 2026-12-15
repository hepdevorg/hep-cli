package byok_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/pkg/byok"
)

const (
	workspaceID = "workspace-1"
	bearer      = "fixture.bearer.token"
	basePath    = "/workspaces/" + workspaceID
	personal    = "/provider-connections"
	workspace   = "/workspace-provider-connections"
	loopback    = "http://localhost:52123/callback"
	expiresAt   = "2026-12-14T13:00:00Z"
	apiKey      = "fixture-api-key"
)

type exchange struct {
	method, path, body string
	status             int
	response           string
}

func withGateway(t *testing.T, exchanges ...exchange) *byok.Client {
	t.Helper()

	var count atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(count.Add(1) - 1)
		if idx >= len(exchanges) {
			t.Error("unexpected extra Gateway request")
			http.Error(w, "unexpected request", http.StatusBadRequest)

			return
		}

		want := exchanges[idx]
		if r.Method != want.method || r.URL.Path != basePath+want.path || r.URL.RawQuery != "" {
			t.Errorf(
				"request %d sent %s %s, want %s %s without query",
				idx,
				r.Method,
				r.URL.Path,
				want.method,
				want.path,
			)
		}

		if r.Header.Get("Authorization") != "Bearer "+bearer || r.Header.Get("Cookie") != "" {
			t.Error("expected only the workspace's bearer authorization")
		}

		data, err := io.ReadAll(r.Body)
		if err != nil || !sameJSON(string(data), want.body) ||
			(want.body != "" && r.Header.Get("Content-Type") != "application/json") {
			t.Errorf("request %d body didn't match the Gateway wire contract", idx)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(want.status)

		if _, err := io.WriteString(w, want.response); err != nil {
			t.Error("could not write Gateway fixture response")
		}
	}))

	t.Cleanup(func() {
		server.Close()

		if requests := int(count.Load()); requests != len(exchanges) {
			t.Errorf("sent %d requests, want %d", requests, len(exchanges))
		}
	})

	return newClient(t, server.URL+"/", server.Client())
}

func newClient(t *testing.T, origin string, transport *http.Client) *byok.Client {
	t.Helper()

	client, err := byok.New(origin, workspaceID, bearer, transport)
	if err != nil {
		t.Fatal(err)
	}

	return client
}

func sameJSON(got, want string) bool {
	if want == "" {
		return got == ""
	}

	var actual, expected any

	return sonic.Unmarshal([]byte(got), &actual) == nil && sonic.Unmarshal([]byte(want), &expected) == nil &&
		reflect.DeepEqual(actual, expected)
}

func TestInventory(t *testing.T) {
	client := withGateway(t,
		exchange{http.MethodGet, "/workspace-provider-options", "", http.StatusOK, `{"data":[
			{"provider":"openai","display_name":"OpenAI","connect":"key","key_owner":"workspace"},
			{"provider":"custom-1","display_name":"Custom","connect":"key","key_owner":"personal"}]}`},
		exchange{http.MethodGet, "/personal-subscriptions", "", http.StatusOK, `{"data":[
			{"subscription":"openai_chatgpt","allowed":true,"available":false},
			{"subscription":"anthropic_subscription","allowed":true,"available":true},
			{"subscription":"openrouter","allowed":false,"available":true},
			{"subscription":"huggingface","allowed":true,"available":true}]}`},
		exchange{http.MethodGet, personal, "", http.StatusOK, `{"data":[
			{"id":"1","provider":"openai","status":"active","retired":true,"revoked":true},
			{"id":"2","provider":"openai","status":"active","retired":true},
			{"id":"3","provider":"huggingface","status":"reauthorization_required"},
			{"id":"4","provider":"custom-1","status":"active","key_hint":"key-private-metadata"}]}`},
		exchange{http.MethodGet, workspace, "", http.StatusOK, `{"data":[
			{"id":"5","provider":"openai","name":"Team","status":"disabled","source":"key"},
			{"id":"6","provider":"openrouter","name":"Research","status":"active","source":"oauth"}]}`},
	)
	ctx := t.Context()

	options, err := client.Options(ctx)
	assertEqual(t, options, []byok.Option{
		{Provider: "openai", DisplayName: "OpenAI", Connect: "key", KeyOwner: "workspace"},
		{Provider: "custom-1", DisplayName: "Custom", Connect: "key", KeyOwner: "personal"},
	}, err)

	subscriptions, err := client.Subscriptions(ctx)
	assertEqual(t, subscriptions, []byok.Subscription{
		{Provider: "openai", Allowed: false},
		{Provider: "anthropic", Allowed: true},
		{Provider: "openrouter", Allowed: false},
		{Provider: "huggingface", Allowed: true},
	}, err)

	own, err := client.Connections(ctx, byok.Personal)
	assertEqual(t, own, []byok.Connection{
		{ID: "1", Provider: "openai", Status: "revoked", Source: "oauth"},
		{ID: "2", Provider: "openai", Status: "retired", Source: "oauth"},
		{ID: "3", Provider: "huggingface", Status: "reauthorization_required", Source: "oauth"},
		{ID: "4", Provider: "custom-1", Status: "active", Source: "key"},
	}, err)

	shared, err := client.Connections(ctx, byok.Workspace)
	assertEqual(t, shared, []byok.Connection{
		{ID: "5", Provider: "openai", Name: "Team", Status: "disabled", Source: "key"},
		{ID: "6", Provider: "openrouter", Name: "Research", Status: "active", Source: "oauth"},
	}, err)
}

func TestAPIKeys(t *testing.T) {
	client := withGateway(t,
		exchange{
			http.MethodPost, workspace,
			`{"provider":"openai","name":"Team","api_key":"` + apiKey + `","settings":{"organization":"org_1"}}`,
			http.StatusCreated, `{"id":"shared","provider":"openai","name":"Team","source":"key","status":"active"}`,
		},
		exchange{
			http.MethodPost, workspace,
			`{"provider":"custom-1","name":"Team","api_key":"` + apiKey + `","parameters":{"header":"value"}}`,
			http.StatusCreated, `{"id":"custom","provider":"custom-1","name":"Team","source":"key","status":"active"}`,
		},
		exchange{
			http.MethodPost, workspace + "/shared/rotate", `{"api_key":"` + apiKey + `"}`,
			http.StatusOK, `{"id":"shared","provider":"openai","name":"Team","source":"key","status":"disabled"}`,
		},
		exchange{
			http.MethodPost, personal + "/custom-keys",
			`{"provider":"custom-1","api_key":"` + apiKey + `","parameters":{"header":"value"},"connection_id":"own"}`,
			http.StatusOK, `{"id":"own","provider":"custom-1","status":"active"}`,
		},
	)
	ctx := t.Context()

	created, err := client.SetAPIKey(ctx, byok.Workspace, "openai", "Team", "", apiKey,
		map[string]string{"organization": "org_1"}, nil)
	assertEqual(
		t,
		created,
		byok.Connection{ID: "shared", Provider: "openai", Name: "Team", Source: "key", Status: "active"},
		err,
	)

	params := map[string]string{"header": "value"}
	custom, err := client.SetAPIKey(ctx, byok.Workspace, "custom-1", "Team", "", apiKey, nil, params)
	assertEqual(
		t,
		custom,
		byok.Connection{ID: "custom", Provider: "custom-1", Name: "Team", Source: "key", Status: "active"},
		err,
	)

	rotated, err := client.SetAPIKey(ctx, byok.Workspace, "openai", "", "shared", apiKey, nil, nil)
	assertEqual(
		t,
		rotated,
		byok.Connection{ID: "shared", Provider: "openai", Name: "Team", Source: "key", Status: "disabled"},
		err,
	)

	own, err := client.SetAPIKey(ctx, byok.Personal, "custom-1", "", "own", apiKey, nil, params)
	assertEqual(t, own, byok.Connection{ID: "own", Provider: "custom-1", Source: "key", Status: "active"}, err)
}

func TestAuthorization(t *testing.T) {
	authCases := []struct {
		name, provider, redirect, endpoint, responseFields string
		start, finish, consentState, attemptID             string
		scope                                              byok.Scope
		result                                             byok.Callback
	}{
		{
			name:           "personal OpenRouter",
			scope:          byok.Personal,
			provider:       "openrouter",
			redirect:       loopback,
			endpoint:       "https://openrouter.ai/auth?state=state-1",
			consentState:   "state-1",
			responseFields: `,"state":"state-1"`,
			start:          `{"redirect_uri":"` + loopback + `"}`,
			finish:         `{"state":"state-1","code":"oauth-code"}`,
			result:         byok.Callback{State: "state-1", Code: "oauth-code"},
		},
		{
			name:           "personal Hugging Face",
			scope:          byok.Personal,
			provider:       "huggingface",
			redirect:       loopback,
			endpoint:       "https://huggingface.co/oauth/authorize?state=state-2",
			consentState:   "state-2",
			responseFields: `,"state":"state-2"`,
			start:          `{"redirect_uri":"` + loopback + `"}`,
			finish:         `{"state":"state-2","code":"oauth-code"}`,
			result:         byok.Callback{State: "state-2", Code: "oauth-code"},
		},
		{
			name:           "fixed personal OpenAI",
			scope:          byok.Personal,
			provider:       "openai",
			redirect:       "http://localhost:1455/auth/callback",
			endpoint:       "https://auth.openai.com/oauth/authorize?state=state-3",
			consentState:   "state-3",
			responseFields: `,"state":"state-3"`,
			start:          `{}`,
			finish:         `{"state":"state-3","code":"oauth-code"}`,
			result:         byok.Callback{State: "state-3", Code: "oauth-code"},
		},
		{
			name:           "QA personal Claude",
			scope:          byok.Personal,
			provider:       "anthropic",
			redirect:       loopback,
			endpoint:       "https://claude.com/cai/oauth/authorize?state=state-4",
			consentState:   "state-4",
			responseFields: `,"state":"state-4"`,
			start:          `{"redirect_uri":"` + loopback + `"}`,
			finish:         `{"state":"state-4","code":"oauth-code"}`,
			result:         byok.Callback{State: "state-4", Code: "oauth-code"},
		},
		{
			name:           "workspace Hugging Face",
			scope:          byok.Workspace,
			provider:       "huggingface",
			redirect:       loopback,
			endpoint:       "https://huggingface.co/oauth/authorize?state=state-5",
			consentState:   "state-5",
			attemptID:      "attempt-5",
			responseFields: `,"attempt_id":"attempt-5"`,
			start:          `{"name":"Team","redirect_uri":"` + loopback + `"}`,
			finish:         `{"attempt_id":"attempt-5","state":"state-5","code":"oauth-code"}`,
			result:         byok.Callback{State: "state-5", Code: "oauth-code"},
		},
		{
			name: "workspace OpenRouter", scope: byok.Workspace, provider: "openrouter", redirect: loopback,
			endpoint: "https://openrouter.ai/auth?state=state-6", consentState: "state-6", attemptID: "attempt-6",
			responseFields: `,"attempt_id":"attempt-6"`, start: `{"name":"Team","redirect_uri":"` + loopback + `"}`,
			finish: `{"attempt_id":"attempt-6","state":"state-6","code":"oauth-code"}`,
			result: byok.Callback{State: "state-6", Code: "oauth-code"},
		},
		{
			name: "headless workspace OpenRouter", scope: byok.Workspace, provider: "openrouter",
			endpoint: "https://openrouter.ai/auth?code_challenge=fixture", attemptID: "attempt-7",
			responseFields: `,"attempt_id":"attempt-7"`, start: `{"name":"Team"}`,
			finish: `{"attempt_id":"attempt-7","code":"oauth-code"}`, result: byok.Callback{Code: "oauth-code"},
		},
	}
	for _, tc := range authCases {
		t.Run(tc.name, func(t *testing.T) {
			path := personal
			if tc.scope == byok.Workspace {
				path = workspace
			}

			path += "/" + tc.provider
			start := `{"authorization_url":"` + tc.endpoint + `","expires_at":"` + expiresAt + `"` + tc.responseFields + `}`

			finish := `{"id":"connected","provider":"` + tc.provider + `","status":"active"`
			if tc.scope == byok.Workspace {
				finish += `,"source":"oauth"`
			}

			client := withGateway(t,
				exchange{http.MethodPost, path + "/authorize", tc.start, http.StatusOK, start},
				exchange{http.MethodPost, path + "/callback", tc.finish, http.StatusOK, finish + `}`},
			)
			ctx := t.Context()

			auth, err := client.Authorize(ctx, tc.scope, tc.provider, "Team", tc.redirect)
			assertEqual(t, auth, byok.Authorization{
				URL: tc.endpoint, State: tc.consentState, AttemptID: tc.attemptID,
				ExpiresAt: time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC),
			}, err)

			connection, err := client.Complete(ctx, tc.scope, tc.provider, auth, tc.result)
			assertEqual(
				t,
				connection,
				byok.Connection{ID: "connected", Provider: tc.provider, Source: "oauth", Status: "active"},
				err,
			)
		})
	}
}

func TestUnsafeInputsStopBeforeSending(t *testing.T) {
	for _, origin := range []string{
		"http://gateway.example", "https://user:secret@gateway.example", "https://gateway.example/path",
		"https://gateway.example/?", "https://gateway.example/#", "https://gateway.example/%2f", "//gateway.example",
	} {
		if _, err := byok.New(origin, workspaceID, bearer, nil); err == nil {
			t.Errorf("accepted unsafe origin %q", origin)
		}
	}

	if _, err := byok.New("https://gateway.example", "%2e%2e", bearer, nil); err == nil {
		t.Error("accepted an ambiguous workspace path")
	}

	client := withGateway(t)
	ctx := t.Context()

	if _, err := client.SetAPIKey(ctx, byok.Workspace, "openai", "", "../outside", apiKey, nil, nil); err == nil {
		t.Error("accepted a connection ID that can escape its route")
	}

	if _, err := client.SetAPIKey(ctx, byok.Personal, "openai", "", "", apiKey, nil, nil); err == nil {
		t.Error("accepted a pasted OpenAI key for a personal connection")
	}

	if _, err := client.Authorize(ctx, byok.Workspace, "anthropic", "Team", loopback); err == nil {
		t.Error("accepted a Claude subscription for a shared connection")
	}

	if _, err := client.Authorize(ctx, byok.Personal, "openai", "", loopback); err == nil {
		t.Error("accepted a variable OpenAI callback")
	}

	if _, err := client.Complete(ctx, byok.Personal, "openai", byok.Authorization{State: "original"},
		byok.Callback{Code: "oauth-code", State: "different"}); err == nil {
		t.Error("accepted a callback with mismatched state")
	}
}

func TestRedirectsDoNotForwardCredentials(t *testing.T) {
	var destRequests atomic.Int32

	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		destRequests.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer destination.Close()

	for _, redirect := range []string{destination.URL + "/target", "/target"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/target" {
				destRequests.Add(1)
				w.WriteHeader(http.StatusOK)

				return
			}

			http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(server.Close)

		transport := server.Client()
		transport.CheckRedirect = func(*http.Request, []*http.Request) error {
			t.Error("SDK used the caller's permissive redirect policy")

			return nil
		}

		client := newClient(t, server.URL, transport)
		_, err := client.Options(t.Context())
		assertStatus(t, err, http.StatusTemporaryRedirect)

		_, err = client.SetAPIKey(t.Context(), byok.Workspace, "openai", "Team", "", apiKey, nil, nil)
		assertStatus(t, err, http.StatusTemporaryRedirect)
	}

	if destRequests.Load() != 0 {
		t.Fatal("redirect target received a credential-bearing request")
	}
}

func TestErrorsExposeOnlyConfirmedCleanupPage(t *testing.T) {
	digest := strings.Repeat("abcd1234", 8)
	page := "https://openrouter.ai/keys/" + digest
	body := func(code, location string) string {
		return `{"code":"` + code + `","detail":"private-provider-message","provider_key_url":"` + location + `"}`
	}
	client := withGateway(t,
		exchange{
			http.MethodPost, personal + "/openrouter/callback", `{"state":"s","error":"access_denied"}`,
			http.StatusBadRequest, `{"detail":"private-provider-message"}`,
		},
		exchange{
			http.MethodPost, personal + "/openrouter/callback", `{"state":"s","code":"value"}`,
			http.StatusConflict, body("openrouter_key_not_kept", page),
		},
		exchange{
			http.MethodPost, personal + "/openrouter/callback", `{"state":"s","code":"value"}`,
			http.StatusConflict, body("openrouter_account_mismatch", page+"?private-provider-message"),
		},
		exchange{
			http.MethodPost, personal + "/openrouter/callback", `{"state":"s","code":"value"}`,
			http.StatusServiceUnavailable, body("openrouter_save_unconfirmed", page),
		},
		exchange{
			http.MethodGet, "/workspace-provider-options", "", http.StatusUnauthorized,
			body("openrouter_key_not_kept", page),
		},
	)
	ctx := t.Context()
	auth := byok.Authorization{State: "s"}
	callback := byok.Callback{Code: "value", State: "s"}

	_, err := client.Complete(ctx, byok.Personal, "openrouter", auth, byok.Callback{State: "s", Error: "access_denied"})
	assertStatus(t, err, http.StatusBadRequest)

	_, err = client.Complete(ctx, byok.Personal, "openrouter", auth, callback)
	if failure := assertStatus(t, err, http.StatusConflict); failure != page {
		t.Error("confirmed OpenRouter error did not expose its deletion page")
	}

	_, err = client.Complete(ctx, byok.Personal, "openrouter", auth, callback)
	if failure := assertStatus(t, err, http.StatusConflict); failure != "" {
		t.Error("accepted a provider deletion page with a query")
	}

	_, err = client.Complete(ctx, byok.Personal, "openrouter", auth, callback)
	if failure := assertStatus(t, err, http.StatusServiceUnavailable); failure != "" {
		t.Error("offered a deletion page when persistence was uncertain")
	}

	_, err = client.Options(ctx)
	if failure := assertStatus(t, err, http.StatusUnauthorized); failure != "" {
		t.Error("exposed a provider link on an unrelated request")
	}
}

func TestAuthorizationRejectsUntrustedConsent(t *testing.T) {
	client := withGateway(t,
		exchange{
			http.MethodPost,
			personal + "/openai/authorize",
			`{}`,
			http.StatusOK,
			`{"authorization_url":"https://auth.openai.com.evil.example/oauth/authorize?state=s","expires_at":"` + expiresAt + `","state":"s"}`,
		},
		exchange{
			http.MethodPost,
			personal + "/openai/authorize",
			`{}`,
			http.StatusOK,
			`{"authorization_url":"https://auth.openai.com/oauth/authorize?state=other","expires_at":"` + expiresAt + `","state":"s"}`,
		},
	)
	for range 2 {
		auth, err := client.Authorize(t.Context(), byok.Personal, "openai", "", "")
		if err == nil || auth.URL != "" {
			t.Fatal("returned an unsafe authorization URL to the caller")
		}
	}
}

func TestInvalidInventoryResponsesDoNotLookEmpty(t *testing.T) {
	client := withGateway(
		t,
		exchange{http.MethodGet, "/workspace-provider-options", "", http.StatusOK, `{"unexpected":[]}`},
		exchange{
			http.MethodGet,
			"/workspace-provider-options",
			"",
			http.StatusOK,
			`{"data":[]}` + strings.Repeat(" ", 4<<20),
		},
	)

	for range 2 {
		if _, err := client.Options(t.Context()); err == nil {
			t.Error("invalid response looked like successful inventory")
		}
	}
}

func assertStatus(t *testing.T, err error, want int) string {
	t.Helper()

	var failure *byok.HTTPError
	if !errors.As(err, &failure) || failure.Status != want {
		t.Fatalf("expected a safe HTTPError with status %d, got %v", want, err)
	}

	if strings.Contains(err.Error(), "private-provider-message") || strings.Contains(err.Error(), "openrouter.ai") {
		t.Fatal("error text exposed raw provider data")
	}

	return failure.ProviderKeyURL
}

func assertEqual[T any](t *testing.T, got, want T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}
