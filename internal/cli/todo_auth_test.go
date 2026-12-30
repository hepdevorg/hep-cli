package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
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
	todoIssuerOrigin = "https://issuer.todo.test"
	todoAPIOrigin    = "https://api.todo.test"
	todoDeviceCode   = "todo-device-private-value"
	todoRefresh      = "todo-refresh-private-value"
	todoRotated      = "todo-rotated-private-value"
	todoAccess       = "todo-access-private-value" + fixtureWorkspaceClaims
	todoNewAccess    = "todo-new-access-private-value" + fixtureWorkspaceClaims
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
	code := cli.Execute(context.Background(), &copyEnv, qaTestArgs(args))

	return code, out.String() + errs.String()
}

func todoAuthEnv(t *testing.T, keyring credentials.Keyring, transport todoAuthTransport) *cli.Env {
	t.Helper()

	home := t.TempDir()

	return &cli.Env{
		Source: config.Source{"HOME": home}, Keyring: keyring, AccountHome: home,
		Todo: &cli.TodoHooks{APIURL: todoAPIOrigin, HTTP: &http.Client{Transport: transport}},
		Gateway: &cli.GatewayHooks{
			Profile: func(name string) (gateway.Profile, error) {
				profile, err := gateway.LookupProfile(name)
				profile.Issuer = todoIssuerOrigin

				return profile, err
			},
			HTTP:  &http.Client{Transport: transport},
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

func TestTodoUsesTheEnvironmentSignIn(t *testing.T) {
	t.Parallel()

	var polls, refreshes, revokes, calls int

	const legacy = credentials.Service + "/session-todo-qa"

	ring := memRing{secrets: map[string]string{legacy: "old-product-session"}}
	now := time.Now()
	env := todoAuthEnv(t, ring, func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.todo.test" {
			calls++

			want := todoAccess
			if refreshes > 1 {
				want = todoNewAccess
			}

			// An answer that leaves the comment's fate unknown, so its digest stays.
			if r.URL.Path == "/v1/items/TODO-9/comments" {
				return todoAuthReply(http.StatusBadGateway, `{}`), nil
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

			if r.Form.Get("client_id") != gateway.HepClient {
				t.Error("the Todo flow did not use the shared hep client")
			}

			if r.URL.Path == "/authorize" && r.Form.Get("resource") != accountsAudience {
				t.Error("device authorization named a product")
			}
		}

		switch r.URL.Path {
		case "/token":
			if r.Form.Get("grant_type") == "refresh_token" {
				if r.Form.Get("resource") != todoAudience || r.Form.Get("workspace_id") != fixtureWorkspace {
					t.Error("the Todo refresh missed the workspace or audience")
				}

				refreshes++
				if refreshes == 1 && r.Form.Get("refresh_token") == initialRefresh {
					return todoAuthReply(http.StatusOK, `{"access_token":"`+todoAccess+`",`+
						`"refresh_token":"`+todoRefresh+`","token_type":"Bearer","expires_in":300}`), nil
				}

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
				if r.Form.Get("resource") != accountsAudience {
					return todoAuthReply(http.StatusBadRequest, `{"error":"invalid_target"}`), nil
				}

				return todoAuthReply(http.StatusOK, `{"access_token":"`+accountAccess+`",`+
					`"refresh_token":"`+initialRefresh+`","token_type":"Bearer","expires_in":300}`), nil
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

	env.Gateway.Now = func() time.Time { return now }

	var intervals []time.Duration

	env.Gateway.Sleep = func(ctx context.Context, interval time.Duration) error {
		intervals = append(intervals, interval)

		return ctx.Err()
	}

	if code, _ := runTodoAuthCLI(env, "todo", "ready"); code != int(exit.Auth) || polls != 0 || calls != 0 {
		t.Fatal("Todo used the retired product credential or started a login")
	}

	code, output := runTodoAuthCLI(env, "login", "--json")
	if code != int(exit.OK) || !strings.Contains(output, `"id":"todo","name":"hepos Todo"`) ||
		!strings.Contains(output, "TODO-4321") {
		t.Fatalf("hepos login for a Todo-only workspace failed (exit %d)", code)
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

	if code, _ = runTodoAuthCLI(env, "todo", "ready", "--env", "prod"); code != int(exit.Auth) || calls != 0 {
		t.Fatalf("QA sign-in was not isolated from production (exit %d, calls %d)", code, calls)
	}

	if code, _ = runTodoAuthCLI(env, "todo", "ready"); code != int(exit.OK) || refreshes != 1 {
		t.Fatalf("Todo did not mint its own token (exit %d, refreshes %d)", code, refreshes)
	}

	now = now.Add(5 * time.Minute)

	// A hook that is stopped while hep renews the sign-in could lose it.
	env.Source["PI_SESSION_ID"] = ompSessionID
	asked := calls

	if out, errs, code := runTodoEnv(env, `{"tool_input":{"id":"TODO-9","body":"Mine"}}`, "todo", "feedback",
		"--sending"); code != int(exit.OK) || out+errs != "" || refreshes != 1 || calls != asked {
		t.Fatalf("--sending: exit %d, %q, refreshes %d, calls %d", code, out+errs, refreshes, calls-asked)
	}

	if code, _ = runTodoAuthCLI(env, "todo", "ready", "--env", "qa"); code != int(exit.OK) || refreshes != 2 {
		t.Fatalf("Todo did not refresh its expired token (exit %d, refreshes %d)", code, refreshes)
	}

	if code, _ = runTodoAuthCLI(env, "todo", "comment", "TODO-9", "Mine"); code != int(exit.Failure) {
		t.Fatalf("a comment without an answer: exit %d", code)
	}

	known, err := os.ReadFile((&planServer{env: env}).record("known"))
	digests := regexp.MustCompile(`"digest":"([0-9a-f]+)"`).FindAllSubmatch(known, -1)

	if err != nil || len(digests) != 2 || !bytes.Equal(digests[0][1], digests[1][1]) {
		t.Fatalf("--sending does not know the comment as `hep todo comment` does: %s (%v)", known, err)
	}

	delete(env.Source, "PI_SESSION_ID")

	code, output = runTodoAuthCLI(env, "logout")
	if code == int(exit.OK) || strings.Contains(output, todoRotated) {
		t.Fatal("unconfirmed logout succeeded or disclosed a credential")
	}

	code, output = runTodoAuthCLI(env, "logout", "--env", "qa", "--json")
	if code != int(exit.OK) || !strings.Contains(output, `"signed_out":true`) || revokes != 2 {
		t.Fatalf("Todo logout did not retry the revoke (exit %d, revokes %d)", code, revokes)
	}

	if ring.secrets[legacy] != "old-product-session" || len(ring.secrets) != 1 {
		t.Fatal("logout touched the retired product credential or kept the shared session")
	}

	code, output = runTodoAuthCLI(env, "todo", "ready", "--env", "qa")
	if code != int(exit.Auth) || !strings.Contains(output, "hep login --env qa") || calls != 3 {
		t.Fatalf("missing Todo sign-in did not fail closed (exit %d, calls %d)", code, calls)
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

			code, output := runTodoAuthCLI(env, "login", "--json")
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
