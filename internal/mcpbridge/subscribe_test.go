package mcpbridge_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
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

// TestRefusedSubscriptionEndsBeforeItsAnswer: a subscription refused on an event stream the
// server keeps open is no longer in flight once the harness reads the refusal, so the
// harness's next request under a renewed credential reopens the session instead of
// stopping the server. Catches the subscription being settled only when its request ends.
func TestRefusedSubscriptionEndsBeforeItsAnswer(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	var once sync.Once

	stop := func() { once.Do(func() { close(release) }) }

	f := bindingFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if c.Method != "resources/subscribe" {
			return false
		}

		stream(t, w, `data: {"jsonrpc":"2.0","id":`+string(c.ID)+
			`,"error":{"code":-32602,"message":"no such resource"}}`+"\n\n")
		<-release

		return true
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	t.Cleanup(stop)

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

	stop()

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}
}

// TestRenewalWithASubscriptionInFlightEndsServe: a subscription in flight holds off a
// reopen: the request under the renewed credential is answered with the restart error and
// Serve ends with ErrSessionExpired, so a late subscription never races a new session.
// Nothing is sent under the renewed credential.
func TestRenewalWithASubscriptionInFlightEndsServe(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	f := bindingFake(t, func(w http.ResponseWriter, _ *http.Request, c call) bool {
		if c.Method != "resources/subscribe" {
			return false
		}

		<-release
		respond(t, w, c.ID, `{}`)

		return true
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)
	t.Cleanup(func() { close(release) })

	r.send(legacyInit)
	r.recv()
	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"file:///a"}}`)

	// The subscription is held on the old session, and the standalone stream (which the
	// fake refuses, so it is not tried again) asked for its credential before the
	// renewal: one asking after it would end Serve itself, before the ping is read.
	timeout := time.NewTimer(waitLimit)
	defer timeout.Stop()

	for subscribed, listened := false, false; !subscribed || !listened; {
		select {
		case req := <-f.requests:
			subscribed = subscribed || req.rpc == "resources/subscribe"
			listened = listened || req.method == http.MethodGet
		case <-timeout.C:
			t.Fatalf("no request from the bridge within %s: resources/subscribe seen %v, standalone GET seen %v",
				waitLimit, subscribed, listened)
		}
	}

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "3" || !strings.Contains(resp.Error.Message, "subscribe again") {
		t.Fatalf("ping with a subscription in flight = %+v", resp)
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

// TestSubscribeDuringReopenGetsTheRestartError: a subscription the harness sends while the
// session is being reopened is not sent (the new session would lack it): it is answered
// with the restart error at once, and Serve ends with ErrSessionExpired.
func TestSubscribeDuringReopenGetsTheRestartError(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})

	f := bindingFake(t, func(_ http.ResponseWriter, r *http.Request, c call) bool {
		if c.Method == "initialize" && r.Header.Get("Authorization") == "Bearer tok-2" {
			<-release
		}

		return false
	})

	var tokens switchable

	tokens.set("tok-1", "p", 1)

	r := start(t, f, tokens.source)

	var once sync.Once

	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	r.send(legacyInit)
	r.recv()
	r.send(initialized)

	// The session is initialized under the first credential before it is renewed.
	for req := range f.requests {
		if req.rpc == "notifications/initialized" {
			break
		}
	}

	tokens.set("tok-2", "p", 2)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)

	// The reopen is under way.
	for req := range f.requests {
		if req.rpc == "initialize" && req.header.Get("Authorization") == "Bearer tok-2" {
			break
		}
	}

	r.send(`{"jsonrpc":"2.0","id":3,"method":"resources/subscribe","params":{"uri":"file:///a"}}`)

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "3" || !strings.Contains(resp.Error.Message, "subscribe again") {
		t.Fatalf("subscription during the reopen = %+v", resp)
	}

	// The reopen (bounded on its own) finishes; Serve returns once it did.
	unblock()

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrSessionExpired) {
		t.Fatalf("Serve = %v, want ErrSessionExpired", err)
	}

	for _, req := range f.recorded() {
		if req.rpc == "resources/subscribe" {
			t.Fatal("the subscription was sent during the reopen")
		}
	}
}
