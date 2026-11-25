package mcpbridge_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// subscribeError answers a resources/subscribe under bearer with a JSON-RPC error over
// HTTP 200, as hepos refuses a resource it does not serve.
func subscribeError(t *testing.T, w http.ResponseWriter, c call) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")

	if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(c.ID)+
		`,"error":{"code":-32602,"message":"no such resource"}}`); err != nil {
		t.Errorf("writing the answer: %v", err)
	}
}

// subscribesUnder lists the resources/subscribe requests sent under bearer.
func subscribesUnder(f *fake, bearer string) []recorded {
	var found []recorded

	for _, req := range f.recorded() {
		if req.rpc == "resources/subscribe" && req.header.Get("Authorization") == "Bearer "+bearer {
			found = append(found, req)
		}
	}

	return found
}

// TestRefusedSubscriptionIsNotCarried: a subscription the server refused with a JSON-RPC
// error (over HTTP 200) is not the harness's, and a reopened session does not get it.
func TestRefusedSubscriptionIsNotCarried(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if c.Method != "resources/subscribe" {
			return false
		}

		subscribeError(t, w, c)

		return true
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"file:///gone"}}`)
	decodeError(t, r.recv())

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":3,"result":{}}` {
		t.Fatalf("ping = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	if again := subscribesUnder(f, "tok-2"); len(again) != 0 {
		t.Fatalf("the refused subscription was sent again: %d", len(again))
	}
}

// TestRefusedReplayFailsTheReopen: a reopened session that refuses (with a JSON-RPC error
// over HTTP 200) a subscription the harness holds is not used: the request gets an error.
func TestRefusedReplayFailsTheReopen(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(w http.ResponseWriter, r *http.Request, c call) bool {
		if c.Method != "resources/subscribe" || r.Header.Get("Authorization") != "Bearer tok-2" {
			return false
		}

		subscribeError(t, w, c)

		return true
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"file:///a"}}`)
	r.recv()

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)

	if resp := decodeError(t, r.recv()); string(resp.ID) != "3" || !strings.Contains(resp.Error.Message, "reopen") {
		t.Fatalf("ping over a reopen that lost a subscription = %+v", resp)
	}
}

// TestSubscriptionInFlightDuringReopen: a subscription the old session accepts after the
// session was reopened under a renewed credential is carried into the new one.
func TestSubscriptionInFlightDuringReopen(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	f := bindingFake(t, func(w http.ResponseWriter, r *http.Request, c call) bool {
		if c.Method != "resources/subscribe" || r.Header.Get("Authorization") != "Bearer tok-1" {
			return false
		}

		select {
		case <-release:
		case <-time.After(waitLimit):
			t.Error("the subscription was never released")
		}

		respond(t, w, c.ID, `{}`)

		return true
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"file:///a"}}`)

	// The subscription is held on the old session while the session is reopened.
	for req := range f.requests {
		if req.rpc == "resources/subscribe" {
			break
		}
	}

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":3,"result":{}}` {
		t.Fatalf("ping = %q", line)
	}

	close(release)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":2,"result":{}}` {
		t.Fatalf("subscription = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	carried := subscribesUnder(f, "tok-2")
	if len(carried) != 1 {
		t.Fatalf("the subscription reached the reopened session %d times", len(carried))
	}

	header(t, carried[0], "Mcp-Session-Id", "sess-tok-2")
}
