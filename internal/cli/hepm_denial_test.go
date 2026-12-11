package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// denialServer exercises credential renewal when hepm rejects a request
// with 403 access_denied, including when it rejects a session reopen.
type denialServer struct {
	*httptest.Server
	authorized atomic.Int64
	denyOnce   atomic.Bool
	// sessions makes initialize open a session (Mcp-Session-Id), and
	// denyReopen denies the second initialize (under a renewed token) and
	// makes the issuer refuse subsequent refreshes for hepm.
	sessions, denyReopen atomic.Bool
	initializes          atomic.Int64
	// answered is closed once the first request is answered.
	answered     chan struct{}
	answeredOnce atomic.Bool
	turnOff      atomic.Bool
	seen         atomic.Pointer[[]string]
}

// denyAccess answers with an RFC 9457 problem and no challenge.
func denyAccess(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)

	if _, err := w.Write([]byte(`{"type":"about:blank","title":"Forbidden","status":403,` +
		`"code":"access_denied","detail":"access_denied"}`)); err != nil {
		t.Error(err)
	}
}

func newDenialServer(t *testing.T, issuer *fakeIssuer) *denialServer {
	t.Helper()

	s := &denialServer{answered: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		auth := r.Header.Get("Authorization")
		appendTo(&s.seen, auth)

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		if strings.Contains(string(body), `"method":"tools/list"`) && s.turnOff.Load() {
			issuer.refuse(hepmAudience)
			denyAccess(t, w)

			return
		}

		initialize := strings.Contains(string(body), `"method":"initialize"`)
		if initialize && s.initializes.Add(1) > 1 && s.denyReopen.Load() {
			issuer.refuse(hepmAudience)
			denyAccess(t, w)

			return
		}

		if s.denyOnce.CompareAndSwap(true, false) {
			denyAccess(t, w)

			return
		}

		claims, _ := claimsOf(strings.TrimPrefix(auth, "Bearer "))
		if !issuer.validAccess(auth, hepmAudience) ||
			!slices.Contains(strings.Fields(claims.Scope), "mcp") {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		s.authorized.Add(1)
		w.Header().Set("Content-Type", "application/json")

		if initialize && s.sessions.Load() {
			w.Header().Set("Mcp-Session-Id", "s-"+strconv.FormatInt(s.initializes.Load(), 10))
		}

		if _, err := w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",` +
			`"capabilities":{},"serverInfo":{"name":"hepm","version":"1"}}}`)); err != nil {
			t.Error(err)
		}

		if s.answeredOnce.CompareAndSwap(false, true) {
			// On the wire before the test goes on.
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}

			close(s.answered)
		}
	}))
	t.Cleanup(s.Close)

	return s
}

// TestHepmAccessDeniedAfterRevocation checks that a 403 followed by a refused
// refresh ends the server with exit 5.
func TestHepmAccessDeniedAfterRevocation(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	server := newDenialServer(t, f.issuer)
	f.hepm = server.URL
	f.login()
	server.turnOff.Store(true)

	stdout, stderr, code := f.run(initialize+`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n",
		"mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != int(exit.Auth) || !strings.Contains(stdout, `"id":2,"error"`) ||
		!strings.Contains(stdout, "hepos MCP Gateway is not part of hep's hepos sign-in") ||
		!strings.Contains(stderr, "run `hep login --env qa`") {
		t.Fatalf("serve after access was revoked = %d, %q, %q", code, stdout, stderr)
	}

	if strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
		t.Fatal("serve printed a token")
	}
}

// TestHepmAccessDeniedRenews: when a fresh credential is available, a
// denied request is retried once without resending the refused credential.
func TestHepmAccessDeniedRenews(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	server := newDenialServer(t, f.issuer)
	f.hepm = server.URL
	f.login()
	f.mustRun("", "install", "hepm", "--yes", "--harness", "omp")
	server.denyOnce.Store(true)

	refreshes := f.issuer.refreshes.Load()

	stdout, stderr, code := f.run(initialize, "mcp", "serve", "--server", "hepm", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"hepm"`) || server.authorized.Load() != 1 ||
		f.issuer.refreshes.Load() != refreshes+1 {
		t.Fatalf("serve after a 403 access_denied = %d, %q, %q", code, stdout, stderr)
	}

	if seen := listOf(&server.seen); len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("the denied token was sent again: %d requests", len(seen))
	}
}

// TestHepmReopenDenied: when reopening a session under a renewed token is
// denied and the issuer refuses another refresh, the server exits with code 5.
func TestHepmReopenDenied(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	server := newDenialServer(t, f.issuer)
	f.hepm = server.URL
	f.login()
	server.sessions.Store(true)
	server.denyReopen.Store(true)

	// The clock the running server reads, moved with the issuer's.
	var offset atomic.Int64

	f.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }

	stdin, input := io.Pipe()
	f.stdin = stdin

	type result struct {
		stdout, stderr string
		code           int
	}

	done := make(chan result, 1)

	go func() {
		stdout, stderr, code := f.run("", "mcp", "serve", "--server", "hepm", "--auth", "login")
		done <- result{stdout, stderr, code}
	}()

	if _, err := io.WriteString(input, initialize); err != nil {
		t.Fatal(err)
	}

	select {
	case <-server.answered:
	case <-time.After(10 * time.Second):
		t.Fatal("initialize was not answered")
	}

	// The token held nears its end: the next request goes under a renewed
	// one, which needs the session reopened.
	shift := int64(14*time.Minute + 30*time.Second)
	offset.Store(shift)
	f.issuer.offset.Store(shift)

	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	var served result

	select {
	case served = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not stop")
	}

	if err := input.Close(); err != nil {
		t.Fatal(err)
	}

	if served.code != int(exit.Auth) || server.initializes.Load() != 2 ||
		!strings.Contains(served.stdout, `"id":2,"error"`) ||
		!strings.Contains(served.stdout, "hepos MCP Gateway is not part of hep's hepos sign-in") {
		t.Fatalf("serve with its reopen denied = %d, %q, %q", served.code, served.stdout, served.stderr)
	}
}
