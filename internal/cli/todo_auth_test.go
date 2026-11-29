package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	todoIssuerOrigin = "https://issuer.todo.test"
	todoAPIOrigin    = "https://api.todo.test"
	todoDeviceCode   = "todo-device-private-value"
	todoRefresh      = "todo-refresh-private-value"
	todoRotated      = "todo-rotated-private-value"
	todoAccess       = "todo-access-private-value"
	todoNewAccess    = "todo-new-access-private-value"
)

type todoAuthTransport func(*http.Request) (*http.Response, error)

func (f todoAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func todoAuthReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func runTodoAuthCLI(env *cli.Env, args ...string) (int, string) {
	var out, errs bytes.Buffer

	copyEnv := *env
	copyEnv.Stdout, copyEnv.Stderr = &out, &errs
	copyEnv.Stdin = strings.NewReader("")
	code := cli.Execute(context.Background(), &copyEnv, args)

	return code, out.String() + errs.String()
}

func todoAuthEnv(t *testing.T, keyring credentials.Keyring, transport todoAuthTransport) *cli.Env {
	t.Helper()

	return &cli.Env{
		Source: config.Source{"HOME": t.TempDir()}, Keyring: keyring,
		Todo: &cli.TodoHooks{
			Issuer: todoIssuerOrigin, APIURL: todoAPIOrigin, HTTP: &http.Client{Transport: transport},
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	}
}

func todoAuthFixtureReply(r *http.Request) *http.Response {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		return todoAuthReply(http.StatusOK, `{"issuer":"`+todoIssuerOrigin+`",`+
			`"device_authorization_endpoint":"`+todoIssuerOrigin+`/authorize",`+
			`"token_endpoint":"`+todoIssuerOrigin+`/token",`+
			`"revocation_endpoint":"`+todoIssuerOrigin+`/revoke"}`)
	case "/authorize":
		return todoAuthReply(http.StatusOK, `{"device_code":"`+todoDeviceCode+`","user_code":"TODO-4321",`+
			`"verification_uri":"`+todoIssuerOrigin+`/approve","interval":1,"expires_in":600}`)
	default:
		return todoAuthReply(http.StatusNotFound, "{}")
	}
}

func TestTodoProductAuthLifecycle(t *testing.T) {
	t.Parallel()

	var polls, refreshes, revokes, calls int

	// A key stored earlier gives way to the newer device sign-in.
	ring := memRing{secrets: map[string]string{
		credentials.Service + "/session-qa": "aggregate-not-todo",
		credentials.Service + "/todo-qa":    "hep_" + strings.Repeat("k", 88),
	}}
	now := time.Now()
	env := todoAuthEnv(t, ring, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.todo.test" {
			calls++

			want := todoAccess
			if refreshes > 0 {
				want = todoNewAccess
			}

			if r.URL.Path != "/v1/ready" || r.Header.Get("Authorization") != "Bearer "+want {
				t.Error("unexpected Todo API route or credential")
			}

			return todoAuthReply(http.StatusOK, `{}`), nil
		}

		if r.URL.Host != "issuer.todo.test" {
			return nil, errors.New("unexpected HTTP host")
		}

		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				return nil, err
			}

			if r.Form.Get("client_id") != "hept-cli" {
				t.Error("the Todo device flow did not use its own public client")
			}

			if r.URL.Path != "/revoke" && r.Form.Get("resource") != "hept-api" {
				t.Error("the Todo device flow did not request its own audience")
			}
		}

		switch r.URL.Path {
		case "/token":
			if r.Form.Get("grant_type") == "refresh_token" {
				refreshes++

				if r.Form.Get("refresh_token") != todoRefresh {
					t.Error("refresh did not use the stored Todo credential")
				}

				return todoAuthReply(http.StatusOK, `{"access_token":"`+todoNewAccess+`",`+
					`"refresh_token":"`+todoRotated+`","token_type":"Bearer","expires_in":300}`), nil
			}

			polls++

			if r.Form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
				r.Form.Get("device_code") != todoDeviceCode {
				t.Error("unexpected device redemption form")
			}

			switch polls {
			case 1:
				return todoAuthReply(http.StatusBadRequest, `{"error":"authorization_pending"}`), nil
			case 2:
				return todoAuthReply(http.StatusBadRequest, `{"error":"slow_down"}`), nil
			default:
				return todoAuthReply(http.StatusOK, `{"access_token":"`+todoAccess+`",`+
					`"refresh_token":"`+todoRefresh+`","token_type":"Bearer","expires_in":300}`), nil
			}
		case "/revoke":
			revokes++

			if r.Form.Get("token") != todoRotated || r.Form.Get("token_type_hint") != "refresh_token" {
				t.Error("logout did not revoke the rotated Todo credential")
			}

			if revokes == 1 {
				return todoAuthReply(http.StatusServiceUnavailable, `{"error":"`+todoRotated+`"}`), nil
			}

			return todoAuthReply(http.StatusOK, "{}"), nil
		default:
			return todoAuthFixtureReply(r), nil
		}
	})

	env.Todo.Now = func() time.Time { return now }

	var intervals []time.Duration

	env.Todo.Sleep = func(ctx context.Context, interval time.Duration) error {
		intervals = append(intervals, interval)

		return ctx.Err()
	}

	code, output := runTodoAuthCLI(env, "login", "--product", "todo", "--json")
	if code != int(exit.OK) || !strings.Contains(output, `"signed_in":true`) ||
		!strings.Contains(output, "TODO-4321") {
		t.Fatalf("Todo login failed (exit %d)", code)
	}

	if len(intervals) != 3 || intervals[0] != time.Second || intervals[1] != time.Second ||
		intervals[2] != 6*time.Second {
		t.Fatalf("unexpected device polling intervals: %v", intervals)
	}

	for _, secret := range []string{todoDeviceCode, todoRefresh, todoAccess} {
		if strings.Contains(output, secret) {
			t.Fatal("login disclosed a device credential")
		}
	}

	if _, stored := ring.secrets[credentials.Service+"/todo-qa"]; stored ||
		!strings.Contains(output, "deleted the stored Todo key") {
		t.Fatal("the device sign-in left the stored Todo key in charge")
	}

	if code, _ = runTodoAuthCLI(env, "todo", "ready", "--env", "prod"); code != int(exit.Auth) || calls != 0 {
		t.Fatalf("QA sign-in was not isolated from production (exit %d, calls %d)", code, calls)
	}

	if code, _ = runTodoAuthCLI(env, "todo", "ready"); code != int(exit.OK) || refreshes != 0 {
		t.Fatalf("Todo did not use its cached token (exit %d, refreshes %d)", code, refreshes)
	}

	now = now.Add(5 * time.Minute)

	if code, _ = runTodoAuthCLI(env, "todo", "ready", "--env", "qa"); code != int(exit.OK) || refreshes != 1 {
		t.Fatalf("Todo did not refresh its expired token (exit %d, refreshes %d)", code, refreshes)
	}

	code, output = runTodoAuthCLI(env, "logout", "--product", "todo")
	if code == int(exit.OK) || strings.Contains(output, todoRotated) {
		t.Fatal("unconfirmed logout succeeded or disclosed a credential")
	}

	code, output = runTodoAuthCLI(env, "logout", "--product", "todo", "--env", "qa", "--json")
	if code != int(exit.OK) || !strings.Contains(output, `"signed_out":true`) || revokes != 2 {
		t.Fatalf("Todo logout did not retry the revoke (exit %d, revokes %d)", code, revokes)
	}

	if ring.secrets[credentials.Service+"/session-qa"] != "aggregate-not-todo" || len(ring.secrets) != 1 {
		t.Fatal("Todo logout touched aggregate credentials or left Todo credentials")
	}

	code, output = runTodoAuthCLI(env, "todo", "ready", "--env", "qa")
	if code != int(exit.Auth) || !strings.Contains(output, "hep login --product todo --env qa") || calls != 2 {
		t.Fatalf("missing Todo sign-in did not fail closed (exit %d, calls %d)", code, calls)
	}
}

func TestTodoLoginFileOptIn(t *testing.T) {
	t.Parallel()

	var polls int

	env := todoAuthEnv(t, downRing{}, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/token" {
			polls++

			return todoAuthReply(http.StatusOK, `{"access_token":"`+todoAccess+`",`+
				`"refresh_token":"`+todoRefresh+`","token_type":"Bearer","expires_in":300}`), nil
		}

		if r.URL.Path == "/revoke" {
			return todoAuthReply(http.StatusOK, "{}"), nil
		}

		return todoAuthFixtureReply(r), nil
	})

	if code, _ := runTodoAuthCLI(env, "login", "--product", "todo"); code != int(exit.Blocked) || polls != 0 {
		t.Fatalf("login without secure storage should fail before approval (exit %d, polls %d)", code, polls)
	}

	if code, _ := runTodoAuthCLI(env, "login", "--product", "todo", "--allow-file-storage"); code != int(exit.OK) {
		t.Fatalf("explicit private file login failed (exit %d)", code)
	}

	path := filepath.Join(env.Source["HOME"], ".config", "hep", "credentials", "session-todo-qa.secret")

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("Todo sign-in did not use a private file: %v", err)
	}

	if code, _ := runTodoAuthCLI(env, "logout", "--product", "todo"); code != int(exit.OK) {
		t.Fatalf("private file logout failed (exit %d)", code)
	}

	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Todo logout left the private credential file")
	}
}

func TestTodoAuthDeviceRefusal(t *testing.T) {
	t.Parallel()

	for _, refusal := range []string{"access_denied", "expired_token", "invalid_target"} {
		t.Run(refusal, func(t *testing.T) {
			t.Parallel()

			ring := memRing{secrets: map[string]string{}}
			env := todoAuthEnv(t, ring, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/token" {
					return todoAuthReply(http.StatusBadRequest, `{"error":"`+refusal+`"}`), nil
				}

				return todoAuthFixtureReply(r), nil
			})

			code, output := runTodoAuthCLI(env, "login", "--product", "todo", "--json")
			if code != int(exit.Auth) || !strings.Contains(output, `"code":"auth"`) ||
				strings.Contains(output, todoDeviceCode) || len(ring.secrets) != 0 {
				t.Fatalf("device refusal did not fail closed (exit %d)", code)
			}
		})
	}
}

func TestTodoAuthRefusesInvalidKeyAndRedirect(t *testing.T) {
	t.Parallel()

	var calls int

	validSecret := "hep_" + strings.Repeat("a", 88)
	env := todoAuthEnv(t, downRing{}, func(r *http.Request) (*http.Response, error) {
		calls++

		if r.URL.Host != "api.todo.test" || r.Header.Get("Authorization") != "Bearer "+validSecret {
			t.Error("Todo API request had the wrong destination or key")
		}

		response := todoAuthReply(http.StatusTemporaryRedirect, "{}")
		response.Header.Set("Location", "https://api.todo.test/elsewhere")

		return response, nil
	})

	const malformedKey = "hep-v1-pasted-incorrect-key"

	env.Source["HEP_TODO_API_KEY"] = malformedKey
	code, output := runTodoAuthCLI(env, "todo", "ready")

	if code != int(exit.Auth) || strings.Contains(output, malformedKey) || calls != 0 {
		t.Fatal("malformed key was accepted, transmitted, or disclosed")
	}

	env.Source["HEP_TODO_API_KEY"] = validSecret
	code, output = runTodoAuthCLI(env, "todo", "ready")

	if code == int(exit.OK) || strings.Contains(output, validSecret) || calls != 1 {
		t.Fatal("Todo key API request did not fail closed on redirect")
	}
}
