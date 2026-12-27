package cli_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	byokConnectionsPath   = "/workspaces/" + acmeWorkspace + "/provider-connections"
	byokWorkspacePath     = "/workspaces/" + acmeWorkspace + "/workspace-provider-connections"
	byokOptionsPath       = "/workspaces/" + acmeWorkspace + "/workspace-provider-options"
	byokSubscriptionsPath = "/workspaces/" + acmeWorkspace + "/personal-subscriptions"
	byokFixtureKey        = "fixture-provider-key-do-not-print"
	byokFixtureCode       = "fixture-oauth-code-do-not-print"
	byokFixtureState      = "fixture-oauth-state-do-not-print"
	byokFixtureID         = "01934c53-8da2-7ddc-9140-9ba6a314423f"
)

func byokFixture(t *testing.T, api http.HandlerFunc) *fixture {
	t.Helper()

	f := newFixture(t)
	workspace := acmeWorkspace
	f.issuer.workspace.Store(&workspace)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f.issuer.validAccess(r.Header.Get("Authorization"), byokAudience) {
			http.Error(w, "wrong bearer audience", http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		api(w, r)
	}))
	t.Cleanup(server.Close)
	f.env = map[string]string{"HEP_GATEWAY_CONTROL_URL": server.URL}
	f.login()

	return f
}

func TestByokStatusScopesAndRedactsCredentials(t *testing.T) {
	t.Parallel()

	f := byokFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + byokConnectionsPath:
			fmt.Fprint(w, `{"data":[{"id":"`+byokFixtureID+`","provider":"anthropic",`+
				`"status":"active","access_token":"`+byokFixtureKey+`"},{"provider":"openrouter"}]}`)
		case "GET " + byokWorkspacePath:
			fmt.Fprint(w, `{"data":[{"id":"`+byokFixtureID+`","provider":"anthropic",`+
				`"status":"active","source":"key","name":"Team key","key_hint":"`+byokFixtureKey+`"}]}`)
		default:
			t.Errorf("unexpected BYOK request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, stderr, code := f.run("", "byok", "claude", "--json")
	if code != 0 || !strings.Contains(out, "anthropic") || strings.Contains(out, "openrouter") ||
		strings.Contains(out+stderr, byokFixtureKey) {
		t.Fatalf("personal status = %d, %s%s", code, out, stderr)
	}

	out, stderr, code = f.run("", "byok", "claude", "--workspace")
	if code != 0 || !strings.Contains(out, "Team key") || strings.Contains(out+stderr, byokFixtureKey) {
		t.Fatalf("workspace status = %d, %s%s", code, out, stderr)
	}
}

func TestByokJSONPassesRunGrantFieldsThrough(t *testing.T) {
	t.Parallel()

	// Regression: hep byok --json dropped run_grant_eligible, ineligible_reason and output_limit_enforced.
	fields := []string{
		`"run_grant_eligible":true,"ineligible_reason":null,"output_limit_enforced":false`,
		`"run_grant_eligible":false,"ineligible_reason":"renewal_pending","output_limit_enforced":true`,
	}

	f := byokFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"`+byokFixtureID+`","provider":"openai","status":"active",`+fields[0]+`},`+
			`{"id":"`+byokFixtureID+`","provider":"openrouter","status":"active",`+fields[1]+`}]}`)
	})

	out, stderr, code := f.run("", "byok", "--json")
	if code != 0 {
		t.Fatalf("byok --json = %d: %s", code, stderr)
	}

	for _, want := range fields {
		if !strings.Contains(out, want) {
			t.Errorf("byok --json lacks %s: %s", want, out)
		}
	}
}

func TestByokSetAPIKeyRequiresExplicitWorkspaceAndNeverPrintsKey(t *testing.T) {
	t.Parallel()

	var writes atomic.Int64

	f := byokFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + byokOptionsPath:
			fmt.Fprint(w, `{"data":[{"provider":"vercel","connect":"key","key_owner":"workspace"}]}`)
		case "POST " + byokWorkspacePath:
			writes.Add(1)

			var body struct {
				Key      string `json:"api_key"`
				Name     string `json:"name"`
				Provider string `json:"provider"`
			}

			err := sonic.ConfigStd.NewDecoder(r.Body).Decode(&body)
			if err != nil || body.Key != byokFixtureKey || body.Name != "vercel" || body.Provider != "vercel" {
				t.Error("key not sent to the chosen provider and scope")
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"id":"`+byokFixtureID+`","provider":"vercel","name":"vercel",`+
				`"status":"active","source":"key","api_key":"`+byokFixtureKey+`"}`)
		default:
			t.Errorf("unexpected BYOK request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, stderr, code := f.run("", "byok", "vercel", "set-api-key", byokFixtureKey)
	if code != int(exit.Usage) || strings.Contains(out+stderr, byokFixtureKey) {
		t.Fatal("argv secret was accepted or echoed")
	}

	_, _, code = f.run(byokFixtureKey, "byok", "vercel", "set-api-key", "--key-stdin")
	if code != int(exit.Usage) || writes.Load() != 0 {
		t.Fatal("personal invocation wrote a shared provider key")
	}

	out, stderr, code = f.run(
		byokFixtureKey+"\n",
		"byok",
		"vercel",
		"set-api-key",
		"--workspace",
		"--key-stdin",
		"--json",
	)
	if code != 0 || writes.Load() != 1 || !strings.Contains(out, "active") ||
		strings.Contains(out+stderr, byokFixtureKey) {
		t.Fatalf("workspace set-api-key = %d, writes %d", code, writes.Load())
	}
}

func TestByokBrowserCallbackCompletesOnceWithoutPastedCode(t *testing.T) {
	t.Parallel()

	var completions atomic.Int64

	authorize := byokConnectionsPath + "/openrouter/authorize"
	complete := byokConnectionsPath + "/openrouter/callback"
	f := byokFixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + byokSubscriptionsPath:
			fmt.Fprint(w, `{"data":[{"subscription":"openrouter","allowed":true,"available":true}]}`)
		case "POST " + authorize:
			var body struct {
				Redirect string `json:"redirect_uri"`
			}

			err := sonic.ConfigStd.NewDecoder(r.Body).Decode(&body)
			if err != nil || !strings.HasPrefix(body.Redirect, "http://localhost:") ||
				!strings.HasSuffix(body.Redirect, "/callback") {
				t.Error("provider authorization did not use a local callback")
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			query := url.Values{"state": {byokFixtureState}, "callback_url": {body.Redirect}}
			fmt.Fprintf(
				w,
				`{"authorization_url":%q,"state":%q,"expires_at":%q}`,
				"https://openrouter.ai/auth?"+query.Encode(),
				byokFixtureState,
				time.Now().Add(time.Minute).Format(time.RFC3339),
			)
		case "POST " + complete:
			completions.Add(1)

			var body struct {
				State string `json:"state"`
				Code  string `json:"code"`
			}

			if err := sonic.ConfigStd.NewDecoder(r.Body).Decode(&body); err != nil ||
				body.Code != byokFixtureCode || body.State != byokFixtureState {
				t.Error("callback did not send the approved code and state")
				w.WriteHeader(http.StatusBadRequest)

				return
			}

			fmt.Fprint(w, `{"id":"`+byokFixtureID+`","provider":"openrouter","status":"active"}`)
		default:
			t.Errorf("unexpected BYOK request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	var handoffPath string

	f.openURL = func(ctx context.Context, target string) error {
		file, err := url.Parse(target)
		if err != nil || file.Scheme != "file" || strings.Contains(target, byokFixtureState) {
			return errors.New("browser launcher received OAuth state instead of a private handoff")
		}

		handoffPath = file.Path

		page, err := credentials.ReadPrivateFile(handoffPath)
		if err != nil {
			return errors.New("browser handoff was not private")
		}

		_, link, _ := strings.Cut(string(page), `href="`)
		link, _, _ = strings.Cut(link, `"`)

		consent, err := url.Parse(html.UnescapeString(link))
		if err != nil || consent.Host != "openrouter.ai" {
			return errors.New("unexpected consent origin")
		}

		callback := consent.Query().Get("callback_url")

		for _, attempt := range []struct {
			state  string
			status int
		}{
			{"wrong-state", http.StatusBadRequest},
			{byokFixtureState, http.StatusOK},
			{byokFixtureState, http.StatusBadRequest},
		} {
			query := url.Values{"state": {attempt.state}, "code": {byokFixtureCode}}

			req, requestErr := http.NewRequestWithContext(ctx, http.MethodGet, callback+"?"+query.Encode(), nil)
			if requestErr != nil {
				return requestErr
			}

			resp, responseErr := http.DefaultClient.Do(req)
			if responseErr != nil {
				return responseErr
			}

			body, readErr := io.ReadAll(resp.Body)
			closeErr := resp.Body.Close()

			if readErr != nil || closeErr != nil || resp.StatusCode != attempt.status ||
				strings.Contains(string(body), byokFixtureCode) {
				return errors.New("browser callback did not enforce status or redaction")
			}
		}

		return nil
	}

	out, stderr, code := f.run("", "byok", "openrouter", "connect", "--json")
	if code != 0 || completions.Load() != 1 || !strings.Contains(out, "openrouter") ||
		strings.Contains(out+stderr, byokFixtureCode) || strings.Contains(out+stderr, byokFixtureState) {
		t.Fatalf("browser connect = %d, completions %d, %s%s", code, completions.Load(), out, stderr)
	}

	if _, err := os.Stat(handoffPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the private handoff remains after sign-in")
	}
}
