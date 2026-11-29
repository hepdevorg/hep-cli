package cli_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// scopedKey is a string with a scoped workspace key's shape (accounts ADR
// 0015): hep_ and 88 base64url characters.
func scopedKey(fill string) string {
	return "hep_" + strings.Repeat(fill, 88/len(fill)+1)[:88]
}

// todoNow is the Todo tests' clock.
var todoNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// todoRequest is one request the Todo test server saw.
type todoRequest struct {
	method, path, body string
	authorization      []string
}

// todoServer is an httptest Todo API that records every request and answers
// with answer (200 {} when nil).
type todoServer struct {
	t        *testing.T
	server   *httptest.Server
	ring     memRing
	home     string
	seen     chan todoRequest
	count    atomic.Int64
	answer   atomic.Pointer[func(w http.ResponseWriter, r *http.Request, n int64)]
	waits    []time.Duration
	terminal bool
	// ringDown makes the OS credential store unreachable.
	ringDown bool
	secret   func(prompt string) ([]byte, error)
}

func newTodoServer(t *testing.T) *todoServer {
	t.Helper()

	s := &todoServer{
		t: t, ring: memRing{secrets: map[string]string{}}, home: t.TempDir(), seen: make(chan todoRequest, 64),
	}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		n := s.count.Add(1)
		s.seen <- todoRequest{
			method: r.Method, path: r.URL.Path, body: string(body), authorization: r.Header.Values("Authorization"),
		}

		if answer := s.answer.Load(); answer != nil {
			(*answer)(w, r, n)

			return
		}

		reply(t, w, http.StatusOK, `{}`)
	}))
	t.Cleanup(s.server.Close)

	return s
}

func (s *todoServer) answerWith(answer func(w http.ResponseWriter, r *http.Request, n int64)) {
	s.answer.Store(&answer)
}

func (s *todoServer) env(stdin string, out, errs *bytes.Buffer) *cli.Env {
	var ring credentials.Keyring = s.ring
	if s.ringDown {
		ring = downRing{}
	}

	return &cli.Env{
		Stdin: strings.NewReader(stdin), Stdout: out, Stderr: errs,
		Source: config.Source{"HOME": s.home}, Keyring: ring,
		Terminal:   func(any) bool { return s.terminal },
		ReadSecret: s.secret,
		Todo: &cli.TodoHooks{
			APIURL: s.server.URL,
			Issuer: s.server.URL,
			HTTP:   s.server.Client(),
			Now:    func() time.Time { return todoNow },
			Sleep: func(ctx context.Context, d time.Duration) error {
				s.waits = append(s.waits, d)

				return ctx.Err()
			},
		},
	}
}

func (s *todoServer) run(stdin string, args ...string) (output string, code int) {
	s.t.Helper()

	var out, errs bytes.Buffer

	code = cli.Execute(context.Background(), s.env(stdin, &out, &errs), args)

	return out.String() + errs.String(), code
}

func (s *todoServer) runWith(source config.Source, args ...string) (output string, code int) {
	s.t.Helper()

	var out, errs bytes.Buffer

	env := s.env("", &out, &errs)
	for name, value := range source {
		env.Source[name] = value
	}

	code = cli.Execute(context.Background(), env, args)

	return out.String() + errs.String(), code
}

// requests drains what the server saw since the last call.
func (s *todoServer) requests() []todoRequest {
	var seen []todoRequest

	for {
		select {
		case r := <-s.seen:
			seen = append(seen, r)
		default:
			return seen
		}
	}
}

// reply answers status with a JSON body: a problem answer from 400 on.
func reply(t *testing.T, w http.ResponseWriter, status int, body string) {
	t.Helper()

	if status >= http.StatusBadRequest {
		w.Header().Set("Content-Type", "application/problem+json")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}

	w.WriteHeader(status)

	if _, err := w.Write([]byte(body)); err != nil {
		t.Error(err)
	}
}

// TestTodoScopedKeyFromStdin stores a key piped to `hep login --product todo
// --auth key --key-stdin`, sends it as the only Authorization header, maps a
// refused grant and a refused key, and never prints the key.
func TestTodoScopedKeyFromStdin(t *testing.T) {
	t.Parallel()

	s := newTodoServer(t)
	key := scopedKey("todoKey0-_")

	output, code := s.run(key+"\n", "login", "--product", "todo", "--auth", "key", "--key-stdin")
	if code != int(exit.OK) || s.ring.secrets[credentials.Service+"/todo-qa"] != key ||
		strings.Contains(output, key) || len(s.requests()) != 0 {
		t.Fatalf("key login: exit %d, %s", code, output)
	}

	output, code = s.run("", "todo", "ready")
	seen := s.requests()

	if code != int(exit.OK) || len(seen) != 1 || seen[0].path != "/v1/ready" ||
		len(seen[0].authorization) != 1 || seen[0].authorization[0] != "Bearer "+key || strings.Contains(output, key) {
		t.Fatalf("read with the stored key: exit %d, %s, %+v", code, output, seen)
	}

	// The store holding the key does not answer: the key may be there, so
	// nothing falls back to the sign-in and nothing is sent.
	s.ringDown = true

	if output, code = s.run("", "todo", "ready"); code == int(exit.OK) || len(s.requests()) != 0 {
		t.Fatalf("unreachable store: exit %d, %s", code, output)
	}

	if output, code = s.run("", "logout", "--product", "todo"); code == int(exit.OK) ||
		s.ring.secrets[credentials.Service+"/todo-qa"] != key {
		t.Fatalf("logout with an unreachable store: exit %d, %s", code, output)
	}

	s.ringDown = false

	// The key lacks the grant a task write needs: the answer names it.
	s.answerWith(func(w http.ResponseWriter, _ *http.Request, _ int64) {
		reply(t, w, http.StatusForbidden, `{"status":403,"code":"grant_required","grant":"todo.write_tasks",`+
			`"detail":"the key lacks todo.write_tasks"}`)
	})

	output, code = s.run(`[{"title":"proof"}]`, "todo", "create", "-")
	seen = s.requests()

	if code != int(exit.Auth) || !strings.Contains(output, "lacks the todo.write_tasks grant") ||
		!strings.Contains(output, "Accounts → Workspace → API keys (https://app.accounts.qa.hep.dev)") ||
		strings.Contains(output, key) || len(seen) != 1 || seen[0].method != http.MethodPost {
		t.Fatalf("refused write: exit %d, %s", code, output)
	}

	// A grant the catalog does not know is never repeated.
	s.answerWith(func(w http.ResponseWriter, _ *http.Request, _ int64) {
		reply(t, w, http.StatusForbidden, `{"status":403,"code":"grant_required","grant":"`+key+`"}`)
	})

	output, code = s.run(`[{"title":"proof"}]`, "todo", "create", "-")
	if code != int(exit.Auth) || !strings.Contains(output, "lacks a grant this command needs") ||
		strings.Contains(output, key) {
		t.Fatalf("unknown grant: exit %d, %s", code, output)
	}

	// Revoked, expired or unknown: 401.
	s.answerWith(func(w http.ResponseWriter, _ *http.Request, _ int64) {
		reply(t, w, http.StatusUnauthorized, `{"status":401,"code":"authentication_required","detail":"`+key+`"}`)
	})

	output, code = s.run("", "todo", "ready")
	if code != int(exit.Auth) || !strings.Contains(output, "unknown, expired or revoked") ||
		!strings.Contains(output, "app.accounts.qa.hep.dev") || strings.Contains(output, key) {
		t.Fatalf("revoked key: exit %d, %s", code, output)
	}

	output, code = s.run("", "logout", "--product", "todo")
	if _, stored := s.ring.secrets[credentials.Service+"/todo-qa"]; code != int(exit.OK) || stored ||
		!strings.Contains(output, "Deleted the stored Todo key") {
		t.Fatalf("logout: exit %d, %s", code, output)
	}

	s.requests()

	if output, code = s.run("", "todo", "ready"); code != int(exit.Auth) || len(s.requests()) != 0 ||
		!strings.Contains(output, "--auth key") {
		t.Fatalf("after logout: exit %d, %s", code, output)
	}
}

// TestTodoScopedKeyRetriesUnavailable: a 503 with a short Retry-After is
// retried at most twice, with the request body each time; a long or missing
// Retry-After is not.
func TestTodoScopedKeyRetriesUnavailable(t *testing.T) {
	t.Parallel()

	s := newTodoServer(t)
	source := config.Source{"HEP_TODO_API_KEY": scopedKey("envKey")}
	unavailable := func(w http.ResponseWriter, retryAfter string) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}

		reply(t, w, http.StatusServiceUnavailable, `{"status":503,"code":"Service Unavailable"}`)
	}

	// A write is never resent: its handler may have run.
	s.answerWith(func(w http.ResponseWriter, _ *http.Request, _ int64) { unavailable(w, "1") })

	var out, errs bytes.Buffer

	env := s.env(`[{"title":"proof"}]`, &out, &errs)
	env.Source["HEP_TODO_API_KEY"] = source["HEP_TODO_API_KEY"]

	code := cli.Execute(context.Background(), env, []string{"todo", "create", "-"})
	if seen := s.requests(); code != int(exit.Failure) || len(seen) != 1 || len(s.waits) != 0 {
		t.Fatalf("503 write: exit %d, %d requests, waits %v", code, len(seen), s.waits)
	}

	// A read is resent after the wait, then succeeds.
	s.count.Store(0)
	s.answerWith(func(w http.ResponseWriter, _ *http.Request, n int64) {
		if n < 3 {
			unavailable(w, "1")

			return
		}

		reply(t, w, http.StatusOK, `{}`)
	})

	output, code := s.runWith(source, "todo", "ready")
	if seen := s.requests(); code != int(exit.OK) || len(seen) != 3 || len(s.waits) != 2 ||
		s.waits[0] != time.Second {
		t.Fatalf("retried read: exit %d, %s, %d requests, waits %v", code, output, len(seen), s.waits)
	}

	date := func(d time.Duration) string { return todoNow.Add(d).UTC().Format(http.TimeFormat) }

	for _, tc := range []struct {
		name, retryAfter string
		requests         int
	}{
		{"short, until the retries run out", "1", 3},
		{"too long to wait", "120", 1},
		{"without Retry-After", "", 1},
		{"not a delay", "soon", 1},
		{"a near date", date(3 * time.Second), 3},
		{"a past date", date(-time.Minute), 3},
		{"a far date", date(time.Minute), 1},
	} {
		s.answerWith(func(w http.ResponseWriter, _ *http.Request, _ int64) { unavailable(w, tc.retryAfter) })

		output, code := s.runWith(source, "todo", "ready")
		if seen := s.requests(); code != int(exit.Failure) || len(seen) != tc.requests ||
			!strings.Contains(output, "try again shortly") {
			t.Errorf("%s: exit %d, %d requests, %s", tc.name, code, len(seen), output)
		}
	}
}

// TestTodoScopedKeyRefusedLocally: a key is never taken from argv, a terminal
// never gets --key-stdin, and a retired or malformed key is never sent.
func TestTodoScopedKeyRefusedLocally(t *testing.T) {
	t.Parallel()

	s := newTodoServer(t)
	key := scopedKey("argvKey")

	for _, args := range [][]string{
		{"login", "--product", "todo", "--auth", "key", key},
		{"login", "--product", "todo", "--auth", "key", "--key-stdin=" + key},
		{"login", "--auth", "key", "--key-stdin"},
		{"login", "--product", "todo", "--key-stdin"},
		{"login", "--product", "todo", "--auth", "token"},
	} {
		output, code := s.run(key+"\n", args...)
		if code != int(exit.Usage) || strings.Contains(output, "argvKey") || len(s.ring.secrets) != 0 {
			t.Errorf("%d args: exit %d, %s", len(args), code, output)
		}
	}

	// No terminal and nothing piped: the prompt cannot run.
	if output, code := s.run("", "login", "--product", "todo", "--auth", "key"); code != int(exit.Blocked) {
		t.Errorf("no terminal: exit %d, %s", code, output)
	}

	for _, malformed := range []string{"hep-v1-" + strings.Repeat("a", 43), key + "a", key[:91] + "+", "sk-other"} {
		output, code := s.run(malformed+"\n", "login", "--product", "todo", "--auth", "key", "--key-stdin")
		if code != int(exit.Usage) || strings.Contains(output, malformed) || len(s.ring.secrets) != 0 {
			t.Errorf("malformed key stored: exit %d, %s", code, output)
		}

		output, code = s.runWith(config.Source{"HEP_TODO_API_KEY": malformed}, "todo", "ready")
		if code != int(exit.Auth) || strings.Contains(output, malformed) || len(s.requests()) != 0 {
			t.Errorf("malformed HEP_TODO_API_KEY: exit %d, %s", code, output)
		}
	}

	// A hep-v1- key stored before the cutover is refused, not sent.
	s.ring.secrets[credentials.Service+"/todo-qa"] = "hep-v1-" + strings.Repeat("r", 43)

	if output, code := s.run("", "todo", "ready"); code != int(exit.Auth) || len(s.requests()) != 0 ||
		strings.Contains(output, "rrrr") || !strings.Contains(output, "--auth key") {
		t.Errorf("retired stored key: exit %d, %s", code, output)
	}

	// In a terminal the key is pasted at the no-echo prompt; --key-stdin is
	// refused there.
	s.terminal = true

	var prompts []string

	s.secret = func(prompt string) ([]byte, error) {
		prompts = append(prompts, prompt)

		return []byte(" " + key + "\n"), nil
	}

	if output, code := s.run(key+"\n", "login", "--product", "todo", "--auth", "key", "--key-stdin"); code !=
		int(exit.Usage) || strings.Contains(output, key) || len(prompts) != 0 {
		t.Errorf("--key-stdin in a terminal: exit %d, %s", code, output)
	}

	output, code := s.run("", "login", "--product", "todo", "--auth", "key", "--json")
	if code != int(exit.OK) || s.ring.secrets[credentials.Service+"/todo-qa"] != key || strings.Contains(output, key) ||
		len(prompts) != 1 || !strings.Contains(prompts[0], "hep_") || !strings.Contains(output, `"auth":"key"`) {
		t.Errorf("prompted key: exit %d, %s, prompts %q", code, output, prompts)
	}

	s.secret = func(string) ([]byte, error) { return nil, errors.New("no terminal") }

	if _, code = s.run("", "login", "--product", "todo", "--auth", "key"); code == int(exit.OK) {
		t.Error("a failed prompt stored a key")
	}
}

// TestGatewayScopedKey: `hep install gateway --auth key --key-stdin` stores a
// hep_ key, the Gateway refusal names the missing grant, `hep gateway token`
// hands the stored key to a harness unchanged, and a stored hep-v1- key is
// refused rather than handed out.
func TestGatewayScopedKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.refusal = `{"status":403,"code":"grant_required","grant":"gateway.execute","detail":"` + testKey + `"}`

	stdout, stderr, code := f.run(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin",
		"--harness", "omp")
	if code != int(exit.Auth) || !strings.Contains(stderr, "lacks the gateway.execute grant") ||
		strings.Contains(stdout+stderr, testKey) || f.keyStored() {
		t.Fatalf("refused grant: exit %d, %s", code, stderr)
	}

	f.refusal = ""

	stdout, stderr, code = f.run(testKey, "install", "gateway", "--auth", "key", "--yes", "--key-stdin",
		"--harness", "omp")
	if code != int(exit.OK) || f.ring.secrets[credentials.Service+"/gateway-qa"] != testKey ||
		strings.Contains(stdout+stderr, testKey) {
		t.Fatalf("install: exit %d, %s", code, stderr)
	}

	if token, _, code := f.run("", "gateway", "token", "--harness", "omp"); code != 0 || token != testKey {
		t.Fatalf("token: exit %d", code)
	}

	const retired = "hep-v1-fixtureretiredkey0123456789"

	f.ring.secrets[credentials.Service+"/gateway-qa"] = retired

	token, stderr, code := f.run("", "gateway", "token", "--harness", "omp")
	if code != int(exit.Auth) || token != "" || strings.Contains(stderr, retired) ||
		!strings.Contains(stderr, "--auth key --key-stdin") {
		t.Fatalf("retired key token: exit %d, %q, %s", code, token, stderr)
	}

	stdout, stderr, code = f.run("", "install", "gateway", "--auth", "key", "--yes", "--harness", "omp")
	if code != int(exit.Auth) || strings.Contains(stdout+stderr, retired) {
		t.Fatalf("install over a retired key: exit %d, %s", code, stderr)
	}

	// Status reports the retired key and never sends it to list models.
	before := f.requests.Load()

	stdout, stderr, code = f.run("", "status", "--json")
	if code != 0 || !strings.Contains(stdout, `"retired"`) || strings.Contains(stdout+stderr, retired) ||
		f.requests.Load() != before {
		t.Fatalf("status with a retired key: exit %d, %s %s", code, stdout, stderr)
	}
}

// TestApprovalsStoredScopedKey: `hep login --product approvals --auth key
// --key-stdin` stores a hep_ key that `hep approvals` sends instead of the
// Approvals sign-in, until `hep logout --product approvals` deletes it.
func TestApprovalsStoredScopedKey(t *testing.T) {
	t.Parallel()

	ring := memRing{secrets: map[string]string{}}
	f := newApprovalsAuthFixture(t, ring)

	var out, errs bytes.Buffer

	env := f.env
	env.Stdin, env.Stdout, env.Stderr = strings.NewReader(approvalsKey+"\n"), &out, &errs

	code := cli.Execute(t.Context(), &env, []string{"login", "--product", "approvals", "--auth", "key", "--key-stdin"})
	if code != int(exit.OK) || ring.secrets[credentials.Service+"/approvals-qa"] != approvalsKey ||
		strings.Contains(out.String()+errs.String(), approvalsKey) {
		t.Fatalf("approvals key login: exit %d, %s%s", code, out.String(), errs.String())
	}

	f.api = func(r *http.Request) *http.Response {
		expectApprovalsCredential(t, r, http.MethodGet, "/v1/proposals/"+proposalID, approvalsKey)

		return approvalsAuthReply(http.StatusUnauthorized, `{"code":"unauthenticated"}`)
	}
	f.run(exit.Auth, "approvals", "status", proposalID)

	if f.apiCalls != 1 || f.authorizes != 0 || f.refreshes != 0 {
		t.Fatal("the stored key was not sent, or the sign-in was used")
	}

	if output := f.run(exit.OK, "logout", "--product", "approvals"); !strings.Contains(output, "Deleted the stored") ||
		len(ring.secrets) != 0 {
		t.Fatalf("logout kept the key: %s", output)
	}

	ring.secrets[credentials.Service+"/approvals-qa"] = "hep-v1-retiredapprovalskey0123456789"

	if output := f.run(exit.Auth, "approvals", "status", proposalID); f.apiCalls != 1 ||
		strings.Contains(output, "retiredapprovalskey") {
		t.Fatalf("a retired stored key was sent or printed: %s", output)
	}
}

// TestRetiredKeysAreNeverSent: hepos MCP Gateway and Registry key modes refuse
// a stored hep-v1- key before any request or tool run, without printing it.
func TestRetiredKeysAreNeverSent(t *testing.T) {
	t.Parallel()

	const retired = "hep-v1-fixtureretiredkey0123456789"

	f := newFixture(t)
	f.ring.secrets[credentials.Service+"/hepm-qa"] = retired

	stdout, stderr, code := f.run("", "mcp", "serve", "--server", "hepm", "--auth", "key")
	if code != int(exit.Auth) || strings.Contains(stdout+stderr, retired) || f.requests.Load() != 0 ||
		!strings.Contains(stderr, "hep install hepm --auth key --key-stdin") {
		t.Errorf("hepm serve with a retired key = %d, %s", code, stderr)
	}

	r, fake := newRegistryFixture(t)
	r.ring.secrets[credentials.Service+"/registry-qa"] = retired

	stdout, stderr, code = r.run("", "install", "registry", "--auth", "key", "--yes", "--agent", "reviewer",
		"--harness", "omp")
	if code != int(exit.Auth) || strings.Contains(stdout+stderr, retired) || r.toolRuns() != nil ||
		fake.requests.Load() != 0 || !strings.Contains(stderr, "hep install registry --auth key --key-stdin") {
		t.Errorf("registry install with a retired key = %d, %s", code, stderr)
	}
}
