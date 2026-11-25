package mcpbridge_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/mcpbridge"
)

// bindingFake is hepos's session binding: initialize opens "sess-<bearer>", and a request
// carrying a session under another bearer gets a JSON-RPC error over HTTP 200. other answers
// what the binding lets through.
func bindingFake(t *testing.T, other func(w http.ResponseWriter, r *http.Request, c call) bool) *fake {
	t.Helper()

	return newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		session := r.Header.Get("Mcp-Session-Id")

		switch {
		case other(w, r, c):
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case c.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-"+bearer)
			respond(t, w, c.ID, `{"protocolVersion":"2025-06-18","capabilities":{}}`)
		case session != "sess-"+bearer && len(c.ID) > 0:
			w.Header().Set("Content-Type", "application/json")

			if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(c.ID)+
				`,"error":{"code":-32600,"message":"the session belongs to another credential"}}`); err != nil {
				t.Errorf("writing the answer: %v", err)
			}
		case session != "sess-"+bearer:
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodDelete || strings.HasPrefix(c.Method, "notifications/"):
			w.WriteHeader(http.StatusAccepted)
		default:
			respond(t, w, c.ID, `{}`)
		}
	})
}

// switchable is a token source the test switches between credentials.
type switchable struct {
	current atomic.Pointer[mcpbridge.Credential]
}

func (s *switchable) set(token, principal string, gen uint64) {
	s.current.Store(&mcpbridge.Credential{Token: token, Principal: principal, Generation: gen})
}

func (s *switchable) source(context.Context, uint64) (mcpbridge.Credential, error) {
	return *s.current.Load(), nil
}

const legacyInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`

// TestStaleCredentialNeverMeetsANewerSession: a credential older than the one the session
// was reopened under, still older when asked for again, is never sent with that session.
func TestStaleCredentialNeverMeetsANewerSession(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(http.ResponseWriter, *http.Request, call) bool { return false })

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":2,"result":{}}` {
		t.Fatalf("ping under the renewed credential = %q", line)
	}

	// A source that hands out the old credential again.
	tokens.set("tok-1", "p", 1)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)

	if resp := decodeError(t, r.recv()); string(resp.ID) != "3" {
		t.Fatalf("stale ping = %+v", resp)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	for _, req := range f.recorded() {
		if req.header.Get("Authorization") == "Bearer tok-1" && req.header.Get("Mcp-Session-Id") == "sess-tok-2" {
			t.Fatalf("%s %s sent the old credential with the new session", req.method, req.rpc)
		}
	}
}

// TestResumeStopsAfterTheSessionWasReopened: a stream of the first session is not resumed
// once another request reopened the session under a renewed credential: its event ids are
// the old session's, and a 404 for them must not end the healthy new one.
func TestResumeStopsAfterTheSessionWasReopened(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(w http.ResponseWriter, r *http.Request, c call) bool {
		switch {
		case r.Method == http.MethodGet && r.Header.Get("Last-Event-ID") != "":
			w.WriteHeader(http.StatusNotFound)
		case c.Method == "tools/call":
			stream(t, w, "retry: 400\nid: e1\ndata: "+
				`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`+"\n\n")
		default:
			return false
		}

		return true
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"x"}}`)

	if line := r.recv(); !strings.Contains(line, "notifications/progress") {
		t.Fatalf("progress = %q", line)
	}

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":6,"method":"ping"}`)

	lines := []string{r.recv(), r.recv()}
	if !strings.Contains(strings.Join(lines, "\n"), `{"jsonrpc":"2.0","id":6,"result":{}}`) {
		t.Fatalf("lines = %q", lines)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v (the healthy session was ended)", err)
	}

	for _, req := range f.recorded() {
		if req.header.Get("Last-Event-ID") != "" {
			t.Fatalf("resumed the old session's stream in session %q", req.header.Get("Mcp-Session-Id"))
		}
	}
}

// TestRenewalUnderSubscriptionsEndsServe: a session holding resource subscriptions is not
// reopened under a renewed credential (the new session would lack them): the request is
// answered and Serve ends with ErrSessionExpired, so the harness starts the server again and
// subscribes anew. Nothing is sent under the renewed credential.
func TestRenewalUnderSubscriptionsEndsServe(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(http.ResponseWriter, *http.Request, call) bool { return false })

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"file:///a"}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"resources/subscribe","params":{"uri":"file:///b"}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":4,"method":"resources/unsubscribe","params":{"uri":"file:///b"}}`)
	r.recv()

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":5,"method":"ping"}`)

	if resp := decodeError(t, r.recv()); string(resp.ID) != "5" ||
		!strings.Contains(resp.Error.Message, "subscribe again") {
		t.Fatalf("ping under a renewed credential with a subscription = %+v", resp)
	}

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrSessionExpired) {
		t.Fatalf("Serve = %v, want ErrSessionExpired", err)
	}

	for _, req := range f.recorded() {
		if req.header.Get("Authorization") == "Bearer tok-2" {
			t.Fatalf("%s %s was sent under the renewed credential", req.method, req.rpc)
		}
	}
}

// TestRenewalAfterUnsubscribeReopens: with every subscription withdrawn, a renewed
// credential reopens the session as usual.
func TestRenewalAfterUnsubscribeReopens(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(http.ResponseWriter, *http.Request, call) bool { return false })

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"file:///a"}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"resources/unsubscribe","params":{"uri":"file:///a"}}`)
	r.recv()

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":4,"result":{}}` {
		t.Fatalf("ping = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}
}

// TestAnotherPrincipalEndsServe: a credential of another principal (a new sign-in, perhaps
// of another workspace) is never sent; the request is answered and Serve ends with
// ErrCredentialChanged, so the harness starts the server again.
func TestAnotherPrincipalEndsServe(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(http.ResponseWriter, *http.Request, call) bool { return false })

	var tokens switchable

	tokens.set("tok-a", "sign-in-a", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)

	// The standalone stream's GET goes out under the first sign-in, before the switch.
	for req := range f.requests {
		if req.method == http.MethodGet {
			break
		}
	}

	tokens.set("tok-b", "sign-in-b", 2)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"x"}}`)

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "2" || !strings.Contains(resp.Error.Message, "sign-in changed") {
		t.Fatalf("answer = %+v", resp)
	}

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrCredentialChanged) {
		t.Fatalf("Serve = %v, want ErrCredentialChanged", err)
	}

	for _, req := range f.recorded() {
		if req.header.Get("Authorization") == "Bearer tok-b" {
			t.Fatalf("%s %s was sent under the other principal", req.method, req.rpc)
		}
	}
}
