package mcpbridge_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/mcpbridge"
)

// TestRenewedCredentialReopensTheSession: hepos binds a session to the bearer that opened
// it and answers a request carrying it under another bearer with a JSON-RPC error over
// HTTP 200. A credential renewed during a session (here at its expiry, without a 401)
// opens a new session with the harness's own initialize before the next request, which
// then carries the new session; the harness sees only its own answers.
func TestRenewedCredentialReopensTheSession(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")

		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case c.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "sess-"+bearer)
			respond(t, w, c.ID, `{"protocolVersion":"2025-06-18","capabilities":{}}`)
		case r.Header.Get("Mcp-Session-Id") != "sess-"+bearer && len(c.ID) > 0:
			w.Header().Set("Content-Type", "application/json")

			if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(c.ID)+
				`,"error":{"code":-32600,"message":"the session belongs to another credential"}}`); err != nil {
				t.Errorf("writing the answer: %v", err)
			}
		case r.Header.Get("Mcp-Session-Id") != "sess-"+bearer:
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodDelete || strings.HasPrefix(c.Method, "notifications/"):
			w.WriteHeader(http.StatusAccepted)
		default:
			respond(t, w, c.ID, `{"tools":[]}`)
		}
	})

	var current atomic.Pointer[mcpbridge.Credential]

	current.Store(&mcpbridge.Credential{Token: "tok-1", Generation: 1})

	r := start(t, f, func(context.Context, uint64) (mcpbridge.Credential, error) { return *current.Load(), nil })

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}` {
		t.Fatalf("answer under the first credential = %q", line)
	}

	// The access token expired; the token source published its successor.
	current.Store(&mcpbridge.Credential{Token: "tok-2", Generation: 2})
	r.send(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":3,"result":{"tools":[]}}` {
		t.Fatalf("answer under the renewed credential = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	for line := range r.lines {
		t.Fatalf("the harness got a line it did not ask for: %q", line)
	}

	var initializes, initializedUnderNew int

	for _, req := range f.recorded() {
		switch {
		case req.rpc == "initialize":
			initializes++
		case req.rpc == "notifications/initialized" && req.header.Get("Authorization") == "Bearer tok-2":
			initializedUnderNew++

			header(t, req, "Mcp-Session-Id", "sess-tok-2")
		case req.rpc == "tools/list" && req.header.Get("Authorization") == "Bearer tok-2":
			header(t, req, "Mcp-Session-Id", "sess-tok-2")
		}
	}

	if initializes != 2 || initializedUnderNew != 1 {
		t.Fatalf("initialize sent %d times, initialized under the new credential %d times", initializes,
			initializedUnderNew)
	}
}
