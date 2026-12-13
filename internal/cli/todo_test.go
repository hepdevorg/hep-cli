package cli_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func TestTodoCommands(t *testing.T) {
	t.Parallel()

	const (
		lean  = `{"id":"TODO-1","title":"Fix it","acceptance":"It works"}`
		claim = `{"id":"TODO-1","title":"Fix it","acceptance":"It works",` +
			`"lease":{"token":12,"expires_at":"2026-11-28T16:00:00Z"}}`
		full = `{"id":"TODO-1","title":"Fix it","acceptance":"It works","kind":"task",` +
			`"body":"Task body","status":"active","rev":8}`
		batch = `[{"title":"First"},{"title":"Second","links":[{"type":"blocks","target":"#0","incoming":true}]}]`
		ask   = `{"blocks":["TODO-1"],"decisions":[{"question":"Which queue?",` +
			`"options":[{"key":"a","label":"Alpha","tradeoff":"Shared","recommended":true,"reason":"Cheaper"},` +
			`{"key":"b","label":"Beta","tradeoff":"Dedicated"},{"key":"c","label":"Gamma","tradeoff":"Manual"}]}]}`
	)

	for _, test := range []struct {
		name, method, target string
		args                 []string
		input, body          string
		response, want       string
	}{
		{
			name: "ready", method: http.MethodGet,
			args: []string{
				"ready", "--project", "TODO-9", "--labels", "backend,urgent", "--skills", "go",
				"--assignee", "any", "--limit", "3", "--after", "6",
			},
			target:   "/v1/ready?after=6&assignee=any&labels=backend%2Curgent&limit=3&project=TODO-9&skills=go",
			response: `{"items":[` + lean + `],"next":9}`,
		},
		{
			name: "claim next", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "--next", "--project", "TODO-9", "--lease-seconds", "90"},
			body: `{"filter":{"project":"TODO-9"},"lease_seconds":90}`, response: claim,
		},
		{
			name: "claim by ID", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "TODO-1"}, body: `{"id":"TODO-1"}`, response: claim,
		},
		{
			name: "full claim", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim", "TODO-1", "--full"}, body: `{"id":"TODO-1","full":true}`,
			response: claim[:len(claim)-1] + `,"kind":"task","body":"Task body"}`,
			want:     `"body":"Task body"`,
		},
		{
			name: "no claim", method: http.MethodPost, target: "/v1/claims",
			args: []string{"claim"}, body: `{"filter":{}}`,
			response: `{"ready":"none","decisions":[{"id":"TODO-4","title":"Pick","kind":"decision","unblocks":2}]}`,
		},
		{
			name: "heartbeat", method: http.MethodPost, target: "/v1/claims/TODO-1/heartbeat",
			args: []string{"heartbeat", "TODO-1", "--lease", "12", "--lease-seconds", "90"},
			body: `{"lease":12,"lease_seconds":90}`, response: `{"expires_at":"2026-11-28T16:00:00Z"}`,
		},
		{
			name: "done discovers and claims in one request", method: http.MethodPost, target: "/v1/claims/TODO-1/complete",
			args:  []string{"done", "TODO-1", "--lease", "12", "--discovered", "-", "--next", "--project", "TODO-9"},
			input: batch, body: `{"lease":12,"discovered":` + batch + `,"claim_next":{"project":"TODO-9"}}`,
			response: `{"discovered":["TODO-5","TODO-6"],"next":` + claim + `}`,
		},
		{
			name: "release", method: http.MethodPost, target: "/v1/claims/TODO-1/release",
			args: []string{"release", "TODO-1", "--lease", "12", "--reason", "capacity"},
			body: `{"lease":12,"reason":"capacity"}`, want: `"id":"TODO-1"`,
		},
		{
			name: "show lean", method: http.MethodGet, target: "/v1/items/TODO-1",
			args: []string{"show", "TODO-1"}, response: lean,
		},
		{
			name: "show full", method: http.MethodGet, target: "/v1/items/TODO-1?full=true",
			args: []string{"show", "TODO-1", "--full"}, response: full, want: `"rev":8`,
		},
		{
			name: "show full decision link", method: http.MethodGet, target: "/v1/items/TODO-1?full=true",
			args:     []string{"show", "TODO-1", "--full", "--env", "qa"},
			response: strings.Replace(full, `"kind":"task"`, `"kind":"decision"`, 1),
			want:     `"inbox":"https://app.todo.qa.hepinfra.dev/inbox?decision=TODO-1"`,
		},
		{
			name: "create", method: http.MethodPost, target: "/v1/items",
			args: []string{"create", "-"}, input: batch, body: `{"items":` + batch + `}`,
			response: `{"ids":["TODO-7","TODO-8"]}`,
		},
		{
			name: "update", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{
				"update", "TODO-1", "--if-rev", "7", "--priority", "0", "--body=", "--labels=",
				"--defer-until", "2026-11-29T17:00:00Z",
			},
			body:     `{"if_rev":7,"priority":0,"body":"","labels":[],"defer_until":"2026-11-29T17:00:00Z"}`,
			response: `{"rev":8}`,
		},
		{
			name: "detach parent", method: http.MethodPatch, target: "/v1/items/TODO-1",
			args: []string{"update", "TODO-1", "--parent="}, body: `{"parent":"-"}`, response: `{"rev":9}`,
		},
		{
			name: "unlink", method: http.MethodDelete, target: "/v1/links?from=TODO-1&to=TODO-2&type=blocks",
			args: []string{"link", "TODO-1", "blocks", "TODO-2", "--remove"}, want: `"removed":true`,
		},
		{
			name: "link", method: http.MethodPost, target: "/v1/links",
			args: []string{"link", "TODO-1", "blocks", "TODO-2"},
			body: `{"from":"TODO-1","to":"TODO-2","type":"blocks"}`, want: `"type":"blocks"`,
		},
		{
			name: "comment", method: http.MethodPost, target: "/v1/items/TODO-1/comments",
			args: []string{"comment", "TODO-1", "I found more work"}, body: `{"body":"I found more work"}`,
			response: `{"id":183}`,
		},
		{
			name: "ask", method: http.MethodPost, target: "/v1/decisions",
			args: []string{"ask", "-"}, input: ask, body: ask,
			response: `{"decisions":["TODO-4"],"inbox":"https://app.todo.hep.dev/inbox?decision=TODO-4"}`,
		},
		{
			name: "wait", method: http.MethodGet, target: "/v1/wait?cursor=8&items=TODO-1%2CTODO-4&timeout=2",
			args:     []string{"wait", "TODO-1", "TODO-4", "--cursor", "8", "--timeout", "2s"},
			response: `{"events":[],"cursor":12}`,
		},
		{
			name: "search", method: http.MethodGet, target: "/v1/items?after=8&labels=backend&query=Fix+it",
			args: []string{"search", "Fix it", "--labels", "backend", "--after", "8"}, response: `{"items":[` + lean + `]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			calls := 0

			stdout, stderr, code := runTodo(t, test.input, func(request *http.Request) (*http.Response, error) {
				calls++

				if request.Method != test.method || request.URL.RequestURI() != test.target {
					t.Errorf(
						"request = %s %s, want %s %s",
						request.Method,
						request.URL.RequestURI(),
						test.method,
						test.target,
					)
				}

				if request.Body != nil {
					body, err := io.ReadAll(request.Body)
					if err != nil || !todoEqualJSON(string(body), test.body) {
						t.Errorf("request body = %s (%v), want %s", body, err, test.body)
					}
				} else if test.body != "" {
					t.Errorf("missing request body, want %s", test.body)
				}

				return todoTestResponse(http.StatusOK, test.response), nil
			}, append([]string{"todo", "--json"}, test.args...)...)
			if calls != 1 || code != 0 || stderr != "" || strings.Count(stdout, "\n") != 1 {
				t.Fatalf("calls=%d, exit=%d, stdout=%q, stderr=%q", calls, code, stdout, stderr)
			}

			if test.want != "" {
				if !strings.Contains(stdout, test.want) {
					t.Fatalf("stdout %q lacks %q", stdout, test.want)
				}
			} else if !todoEqualJSON(stdout, test.response) {
				t.Fatalf("stdout = %q, want %q", stdout, test.response)
			}
		})
	}
}

func TestTodoCanceledCompletionText(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusOK, `{"discovered":["TODO-7"]}`), nil
	}, "todo", "done", "TODO-1", "--lease", "12", "--outcome", "canceled")
	if code != 0 || stderr != "" || stdout != "Canceled.\nDiscovered: TODO-7\n" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoReadsBatchFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "batch.json")
	if err := os.WriteFile(path, []byte(`[{"title":"First batch item"}]`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := runTodo(t, "ignored", func(request *http.Request) (*http.Response, error) {
		if request.Body == nil {
			t.Fatal("missing create body")
		}

		body, err := io.ReadAll(request.Body)
		if err != nil || !todoEqualJSON(string(body), `{"items":[{"title":"First batch item"}]}`) {
			t.Errorf("body = %q, error = %v", body, err)
		}

		return todoTestResponse(http.StatusCreated, `{"ids":["TODO-1"]}`), nil
	}, "todo", "create", path)
	if code != 0 || stderr != "" || stdout != "Created: TODO-1\n" {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoErrorExitsAndRedaction(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		status  int
		problem string
		want    exit.Code
	}{
		{http.StatusForbidden, "read_only", exit.Auth},
		{http.StatusNotFound, "not_found", exit.NotFound},
		{http.StatusConflict, "lease_lost", exit.Conflict},
		{http.StatusConflict, "revision_conflict", exit.Conflict},
		{http.StatusBadRequest, "invalid", exit.Usage},
		{http.StatusTooManyRequests, "rate_limited", exit.Failure},
	} {
		t.Run(test.problem, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
				return todoTestResponse(test.status, `{"code":"`+test.problem+`","detail":"private-marker"}`), nil
			}, "todo", "claim", "--json")
			if code != int(test.want) || stdout != "" || !strings.Contains(stderr, test.problem) ||
				strings.Contains(stderr, "private-marker") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}
		})
	}
}

func TestTodoInvalidUsageDoesNotSendRequests(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"claim", "TODO-1", "--next"},
		{"done", "TODO-1"},
		{"create", "-"},
		{"ask", "-"},
		{"update", "TODO-1", "--defer-until", "private-marker"},
		{"wait", "--timeout", "900ms"},
		{"answer", "private-marker"},
	} {
		stdout, stderr, code := runTodo(t, "not JSON", func(_ *http.Request) (*http.Response, error) {
			t.Fatal("invalid usage sent a request")

			return nil, nil
		}, append([]string{"todo", "--json"}, args...)...)
		if code != int(exit.Usage) || stdout != "" || strings.Contains(stderr, "private-marker") {
			t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
		}
	}
}

func TestTodoHelp(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"todo"}, {"todo", "--help"}} {
		stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
			t.Fatal("help sent a request")

			return nil, nil
		}, args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "Available Commands:") {
			t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
		}
	}
}

func TestTodoTextClaim(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodo(t, "", func(_ *http.Request) (*http.Response, error) {
		return todoTestResponse(http.StatusOK, `{"id":"TODO-1","title":"Fix it",`+
			`"acceptance":"Ship\u001b[2Jtests","lease":{"token":12,"expires_at":"2026-11-28T16:00:00Z"}}`), nil
	}, "todo", "claim")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "Lease: 12") ||
		!strings.Contains(stdout, "Acceptance: Ship") || strings.Contains(stdout, "\x1b") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

type todoRoundTripFunc func(*http.Request) (*http.Response, error)

func (f todoRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func runTodo(
	t *testing.T, input string, handler todoRoundTripFunc, args ...string,
) (stdout, stderr string, code int) {
	t.Helper()

	var out, errs bytes.Buffer

	key, home := "hep_"+strings.Repeat("a", 88), t.TempDir()
	env := &cli.Env{
		Stdin:       strings.NewReader(input),
		Stdout:      &out,
		Stderr:      &errs,
		Source:      config.Source{"HOME": home, "HEP_TODO_API_KEY": key},
		AccountHome: home,
		Todo: &cli.TodoHooks{
			APIURL: "https://todo.example.test",
			HTTP: &http.Client{Transport: todoRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				if request.Body != nil {
					defer func() {
						if err := request.Body.Close(); err != nil {
							t.Errorf("close request body: %v", err)
						}
					}()
				}

				if request.Header.Get("Authorization") != "Bearer "+key || request.URL.Host != "todo.example.test" {
					t.Error("request did not use the injected host and Todo credential")
				}

				return handler(request)
			})},
		},
	}
	code = cli.Execute(context.Background(), env, qaTestArgs(args))

	return out.String(), errs.String(), code
}

func todoTestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func todoEqualJSON(got, want string) bool {
	var a, b any

	return sonic.UnmarshalString(got, &a) == nil && sonic.UnmarshalString(want, &b) == nil && reflect.DeepEqual(a, b)
}
