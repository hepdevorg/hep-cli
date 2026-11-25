package mcpbridge_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/mcpbridge"
)

// TestRefusedSubscriptionDoesNotCount: a subscription the server refused with a JSON-RPC
// error (over HTTP 200) is not the harness's: a renewed credential still reopens the session.
func TestRefusedSubscriptionDoesNotCount(t *testing.T) {
	t.Parallel()

	f := bindingFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if c.Method != "resources/subscribe" {
			return false
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(c.ID)+
			`,"error":{"code":-32602,"message":"no such resource"}}`); err != nil {
			t.Errorf("writing the answer: %v", err)
		}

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
}

// TestSubscriptionAcceptedAfterReopenEndsServe: a subscription the old session accepts after
// the session was reopened under a renewed credential is not in the new session: the
// subscribe request is answered with the restart error (never a false success), then Serve
// ends with ErrSessionExpired, so the harness starts the server again and subscribes anew.
func TestSubscriptionAcceptedAfterReopenEndsServe(t *testing.T) {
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

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "2" || !strings.Contains(resp.Error.Message, "subscribe again") {
		t.Fatalf("the subscription the replaced session accepted = %+v", resp)
	}

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrSessionExpired) {
		t.Fatalf("Serve = %v, want ErrSessionExpired", err)
	}
}
