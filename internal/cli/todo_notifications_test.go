package cli_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestTodoNotificationsUseOnlyPersonOAuth(t *testing.T) {
	t.Parallel()

	const (
		path       = "/v1/me/notifications"
		preference = `{"digest_cadence":null,"urgent_ping":false,"timezone":"UTC",` +
			`"effective":{"digest_cadence":"daily","urgent_ping":false,"timezone":"UTC"}}`
	)

	var (
		reads, writes int
		refuse        bool
	)

	env := todoAuthEnv(t, memRing{secrets: map[string]string{}}, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.todo.test" {
			if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer "+todoAccess {
				t.Error("unexpected Todo destination or authority")
			}

			switch r.Method {
			case http.MethodGet:
				reads++

				if refuse {
					return todoAuthReply(http.StatusForbidden, `{"code":"grant_required","grant":"todo.read"}`), nil
				}
			case http.MethodPut:
				writes++

				var input map[string]any

				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}

				if err = sonic.Unmarshal(body, &input); err != nil {
					t.Fatal(err)
				}

				cadence, present := input["digest_cadence"]
				if !present || cadence != nil || input["urgent_ping"] != false || input["timezone"] != "UTC" {
					t.Fatal("replacement did not encode inherited cadence, explicit off, and the chosen zone")
				}

				if writes == 2 {
					return todoAuthReply(http.StatusServiceUnavailable, `{"code":"projection_pending"}`), nil
				}
			default:
				t.Fatal("unexpected notification method")
			}

			return todoAuthReply(http.StatusOK, preference), nil
		}

		if r.URL.Path == "/token" {
			if r.PostFormValue("resource") == accountsAudience {
				return todoAuthReply(http.StatusOK, `{"access_token":"`+accountAccess+`",`+
					`"refresh_token":"`+initialRefresh+`","token_type":"Bearer","expires_in":3600}`), nil
			}

			return todoAuthReply(http.StatusOK, `{"access_token":"`+todoAccess+`",`+
				`"refresh_token":"`+todoRefresh+`","token_type":"Bearer","expires_in":3600}`), nil
		}

		return todoAuthFixtureReply(r), nil
	})
	raw := "hep_" + strings.Repeat("a", 88)
	env.Source["HEP_TODO_API_KEY"] = raw

	code, output := runTodoAuthCLI(env, "todo", "notifications", "get")
	if code != int(exit.Auth) || reads != 0 || strings.Contains(output, raw) {
		t.Fatalf("a raw key authorized the prefs command or was exposed (exit %d)", code)
	}

	if code, _ = runTodoAuthCLI(env, "login"); code != int(exit.OK) {
		t.Fatalf("Todo device login failed (exit %d)", code)
	}

	code, output = runTodoAuthCLI(env, "todo", "notifications", "get")
	if code != int(exit.OK) || reads != 1 || !strings.Contains(output, `"effective"`) {
		t.Fatalf("expected the effective preferences from exactly one GET (exit %d)", code)
	}

	code, _ = runTodoAuthCLI(env, "todo", "notifications", "set", "--timezone", "UTC")
	if code != int(exit.Usage) || writes != 0 {
		t.Fatalf("incomplete replacement reached the API (exit %d)", code)
	}

	args := []string{"todo", "notifications", "set", "--digest", "inherit", "--urgent", "off", "--timezone", "UTC"}
	if code, _ = runTodoAuthCLI(env, args...); code != int(exit.OK) || writes != 1 {
		t.Fatalf("expected a successful one-shot replacement (exit %d, requests %d)", code, writes)
	}

	code, output = runTodoAuthCLI(env, args...)
	if code == int(exit.OK) || writes != 2 || strings.Contains(output, raw) || strings.Contains(output, todoAccess) {
		t.Fatalf("refused replacement was replayed, treated as saved, or disclosed credentials (exit %d)", code)
	}

	// A sign-in's refusal names the grant but no key.
	refuse = true

	code, output = runTodoAuthCLI(env, "todo", "notifications", "get")
	if code != int(exit.Auth) || !strings.Contains(output, "grant_required: the todo.read grant is missing") ||
		strings.Contains(output, "key") {
		t.Fatalf("sign-in grant refusal: exit %d, %s", code, output)
	}
}
