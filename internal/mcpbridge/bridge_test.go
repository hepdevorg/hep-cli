package mcpbridge_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/mcpbridge"
)

const (
	initialized = `{"jsonrpc":"2.0","method":"notifications/initialized"}`
	waitLimit   = 10 * time.Second
)

// recorded is one request the fake MCP server received.
type recorded struct {
	header http.Header
	method string
	rpc    string // the JSON-RPC method of a POST
	body   []byte
}

// call is what the fake reads from a POSTed message.
type call struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Name string `json:"name"`
	} `json:"params"`
}

// fake is a Streamable HTTP MCP server; handle answers every request it records.
type fake struct {
	srv      *httptest.Server
	requests chan recorded
}

func newFake(t *testing.T, handle func(w http.ResponseWriter, r *http.Request, c call)) *fake {
	t.Helper()

	f := &fake{requests: make(chan recorded, 256)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the request body: %v", err)

			return
		}

		var c call
		if r.Method == http.MethodPost {
			if err := sonic.Unmarshal(body, &c); err != nil && body[0] != '[' {
				t.Errorf("the bridge POSTed invalid JSON: %v", err)
			}
		}

		f.requests <- recorded{method: r.Method, header: r.Header.Clone(), body: body, rpc: c.Method}

		handle(w, r, c)
	}))
	t.Cleanup(f.srv.Close)

	return f
}

// recorded returns the requests received so far.
func (f *fake) recorded() []recorded {
	var all []recorded

	for {
		select {
		case req := <-f.requests:
			all = append(all, req)
		default:
			return all
		}
	}
}

func find(t *testing.T, all []recorded, method, rpc string) recorded {
	t.Helper()

	for _, req := range all {
		if req.method == method && req.rpc == rpc {
			return req
		}
	}

	t.Fatalf("no %s %s request among %d", method, rpc, len(all))

	return recorded{}
}

func respond(t *testing.T, w http.ResponseWriter, id json.RawMessage, result string) {
	t.Helper()

	w.Header().Set("Content-Type", "application/json")

	if _, err := io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(id)+`,"result":`+result+`}`); err != nil {
		t.Errorf("writing the answer: %v", err)
	}
}

func stream(t *testing.T, w http.ResponseWriter, events ...string) {
	t.Helper()

	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)

	for _, event := range events {
		if _, err := io.WriteString(w, event); err != nil {
			t.Errorf("writing an event: %v", err)

			return
		}

		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("flushing an event: %v", err)
		}
	}
}

// standard answers the lifecycle: initialize with a session, the initialized notification,
// no standalone stream, and DELETE.
func standard(t *testing.T, w http.ResponseWriter, r *http.Request, c call, version string) bool {
	t.Helper()

	switch {
	case r.Method == http.MethodGet:
		w.WriteHeader(http.StatusMethodNotAllowed)
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusOK)
	case c.Method == "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		respond(t, w, c.ID, `{"protocolVersion":"`+version+`","capabilities":{}}`)
	case strings.HasPrefix(c.Method, "notifications/"):
		w.WriteHeader(http.StatusAccepted)
	default:
		return false
	}

	return true
}

// run is one Serve call with the harness's end of its pipes.
type run struct {
	t      *testing.T
	stdin  *io.PipeWriter
	lines  chan string
	done   chan error
	log    *bytes.Buffer // read only after done
	result *error
}

func staticToken(token string) mcpbridge.TokenSource {
	return func(context.Context, uint64) (mcpbridge.Credential, error) {
		return mcpbridge.Credential{Token: token, Generation: 1}, nil
	}
}

func start(t *testing.T, f *fake, token mcpbridge.TokenSource) *run {
	t.Helper()

	return startWith(t, f, token, func(*mcpbridge.Config) {})
}

// startWith is start with the configuration edited by configure.
func startWith(
	t *testing.T,
	f *fake,
	token mcpbridge.TokenSource,
	configure func(*mcpbridge.Config),
) *run {
	t.Helper()

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &run{t: t, stdin: inW, lines: make(chan string, 64), done: make(chan error, 1), log: &bytes.Buffer{}}

	go func() {
		defer close(r.lines)

		scanner := bufio.NewScanner(outR)
		scanner.Buffer(make([]byte, 64<<10), 16<<20)

		for scanner.Scan() {
			r.lines <- scanner.Text()
		}
	}()

	cfg := mcpbridge.Config{
		Endpoint: f.srv.URL + "/mcp", HTTP: f.srv.Client(), Token: token, UserAgent: "hep-test/1", Log: r.log,
	}
	configure(&cfg)

	go func() {
		err := mcpbridge.Serve(t.Context(), cfg, inR, outW)
		outW.CloseWithError(io.EOF)

		r.done <- err
	}()

	t.Cleanup(func() {
		if err := r.finish(); err != nil && !errors.Is(err, mcpbridge.ErrSessionExpired) &&
			!errors.Is(err, mcpbridge.ErrCredentialChanged) {
			t.Errorf("Serve = %v", err)
		}
	})

	return r
}

func (r *run) send(line string) {
	r.t.Helper()

	if _, err := io.WriteString(r.stdin, line+"\n"); err != nil {
		r.t.Fatalf("writing to the bridge: %v", err)
	}
}

func (r *run) recv() string {
	r.t.Helper()

	select {
	case line, ok := <-r.lines:
		if !ok {
			r.t.Fatal("the bridge closed its output")
		}

		return line
	case <-time.After(waitLimit):
		r.t.Fatal("no line from the bridge")
	}

	return ""
}

// finish closes the bridge's stdin and returns Serve's result.
func (r *run) finish() error {
	r.t.Helper()

	if err := r.stdin.Close(); err != nil {
		r.t.Errorf("closing stdin: %v", err)
	}

	return r.wait()
}

func (r *run) wait() error {
	r.t.Helper()

	if r.result != nil {
		return *r.result
	}

	select {
	case err := <-r.done:
		r.result = &err

		return err
	case <-time.After(waitLimit):
		r.t.Fatal("Serve did not return")
	}

	return nil
}

type rpcError struct {
	ID    json.RawMessage `json:"id"`
	Error *struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error"`
}

func decodeError(t *testing.T, line string) rpcError {
	t.Helper()

	var resp rpcError
	if err := sonic.UnmarshalString(line, &resp); err != nil || resp.Error == nil {
		t.Fatalf("not a JSON-RPC error: %q (%v)", line, err)
	}

	return resp
}

func header(t *testing.T, req recorded, name, want string) {
	t.Helper()

	if got := req.header.Get(name); got != want {
		t.Errorf("%s %s: %s = %q, want %q", req.method, req.rpc, name, got, want)
	}
}

// TestSessionAndVersionHeaders: after initialize, later requests carry the session the
// server assigned and the version it negotiated; every request carries the credential and
// the transport headers; closing stdin ends the session with DELETE.
func TestSessionAndVersionHeaders(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if !standard(t, w, r, c, "2025-06-18") {
			respond(t, w, c.ID, `{"tools":[]}`)
		}
	})
	r := start(t, f, staticToken("tok-1"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)

	if line := r.recv(); !strings.Contains(line, `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize answer = %q", line)
	}

	r.send(initialized)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}` {
		t.Fatalf("tools/list answer = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	all := f.recorded()

	initialize := find(t, all, http.MethodPost, "initialize")
	header(t, initialize, "Mcp-Session-Id", "")
	header(t, initialize, "Mcp-Protocol-Version", "")
	header(t, initialize, "Authorization", "Bearer tok-1")
	header(t, initialize, "Content-Type", "application/json")
	header(t, initialize, "Accept", "application/json, text/event-stream")
	header(t, initialize, "User-Agent", "hep-test/1")

	for _, rpc := range []string{"notifications/initialized", "tools/list"} {
		req := find(t, all, http.MethodPost, rpc)
		header(t, req, "Mcp-Session-Id", "sess-1")
		header(t, req, "Mcp-Protocol-Version", "2025-06-18")
		header(t, req, "Authorization", "Bearer tok-1")
		header(t, req, "Mcp-Method", "")
	}

	closing := find(t, all, http.MethodDelete, "")
	header(t, closing, "Mcp-Session-Id", "sess-1")
	header(t, closing, "Authorization", "Bearer tok-1")
}

// TestStandardHeaders: from protocol 2026-07-28 on (taken from the message's
// _meta["io.modelcontextprotocol/protocolVersion"], the request metadata of that revision)
// requests carry Mcp-Method and Mcp-Name, as the go-sdk sets them; before it they do not,
// and a version under any other _meta key is not read.
func TestStandardHeaders(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		if len(c.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)

			return
		}

		respond(t, w, c.ID, `{}`)
	})
	r := start(t, f, staticToken("tok"))

	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
		`"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"}}`

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{},` + meta + `}}`)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"hep://doc/1",` + meta + `}}`)
	r.send(`{"jsonrpc":"2.0","id":3,"method":"prompts/get","params":{"name":"brief",` + meta + `}}`)
	r.send(`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{` + meta + `}}`)
	r.send(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":1,` + meta + `}}`)
	r.send(`{"jsonrpc":"2.0","id":5,"method":"ping","params":{"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2025-11-25"}}}`)
	r.send(`{"jsonrpc":"2.0","id":6,"method":"completion/complete","params":{"_meta":{` +
		`"protocolVersion":"2026-07-28"}}}`)

	for range 6 {
		r.recv()
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	all := f.recorded()
	want := map[string]string{
		"tools/call": "search", "resources/read": "hep://doc/1", "prompts/get": "brief", "tools/list": "",
		"notifications/progress": "",
	}

	for rpc, name := range want {
		req := find(t, all, http.MethodPost, rpc)
		header(t, req, "Mcp-Protocol-Version", "2026-07-28")
		header(t, req, "Mcp-Method", rpc)
		header(t, req, "Mcp-Name", name)
	}

	ping := find(t, all, http.MethodPost, "ping")
	header(t, ping, "Mcp-Protocol-Version", "2025-11-25")
	header(t, ping, "Mcp-Method", "")

	other := find(t, all, http.MethodPost, "completion/complete")
	header(t, other, "Mcp-Protocol-Version", "")
	header(t, other, "Mcp-Method", "")

	for _, req := range all {
		if req.method == http.MethodDelete {
			t.Error("DELETE sent without a session")
		}
	}
}

// TestBusyAnswersAtOnce: at the in-flight limit a further request is answered busy at
// once, without waiting for a slot, and notifications still go out.
func TestBusyAnswersAtOnce(t *testing.T) {
	t.Parallel()

	const limit = 32

	release := make(chan struct{})

	var started atomic.Int64

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if len(c.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)

			return
		}

		started.Add(1)

		select {
		case <-release:
		case <-r.Context().Done():
			return
		}

		respond(t, w, c.ID, `{}`)
	})
	r := start(t, f, staticToken("tok"))

	for i := range limit {
		r.send(`{"jsonrpc":"2.0","id":` + strconv.Itoa(i+1) + `,"method":"tools/call","params":{"name":"slow"}}`)
	}

	r.send(`{"jsonrpc":"2.0","id":"extra","method":"tools/call","params":{"name":"slow"}}`)

	resp := decodeError(t, r.recv())
	if string(resp.ID) != `"extra"` || resp.Error.Code != -32000 ||
		!strings.Contains(resp.Error.Message, "32 requests") {
		t.Fatalf("busy answer = %+v", resp)
	}

	r.send(`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`)

	deadline := time.After(waitLimit)

	for notified := false; !notified; {
		select {
		case req := <-f.requests:
			notified = req.rpc == "notifications/roots/list_changed"
		case <-deadline:
			t.Fatal("the notification was not forwarded while every slot was taken")
		}
	}

	close(release)

	for range limit {
		if line := r.recv(); strings.Contains(line, `"error"`) {
			t.Fatalf("answer = %q", line)
		}
	}

	if got := started.Load(); got != limit {
		t.Fatalf("POSTed %d requests, want %d", got, limit)
	}
}

// TestModernCancelEndsTheRequest: notifications/cancelled for an in-flight request of
// protocol 2026-07-28 closes that request's HTTP request (its stream) instead of being
// POSTed, and the harness gets no answer for it.
func TestModernCancelEndsTheRequest(t *testing.T) {
	t.Parallel()

	cancelled := make(chan struct{})
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if c.Params.Name != "slow" {
			respond(t, w, c.ID, `{}`)

			return
		}

		stream(t, w, "id: s-1\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		<-r.Context().Done()
		close(cancelled)
	})
	r := start(t, f, staticToken("tok"))

	const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}`

	r.send(`{"jsonrpc":"2.0","id":"c-1","method":"tools/call","params":{"name":"slow",` + meta + `}}`)

	if line := r.recv(); !strings.Contains(line, "notifications/progress") {
		t.Fatalf("first line = %q", line)
	}

	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"c-1",` + meta + `}}`)

	select {
	case <-cancelled:
	case <-time.After(waitLimit):
		t.Fatal("the cancelled request's stream stayed open")
	}

	r.send(`{"jsonrpc":"2.0","id":"c-2","method":"tools/call","params":{"name":"fast",` + meta + `}}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":"c-2","result":{}}` {
		t.Fatalf("line after the cancellation = %q, want the next answer only", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	for _, req := range f.recorded() {
		if req.rpc == "notifications/cancelled" {
			t.Fatal("the cancellation was POSTed")
		}
	}
}

// TestLegacyCancelIsForwarded: before protocol 2026-07-28 notifications/cancelled is a
// message the server reads, so it is POSTed with the session.
func TestLegacyCancelIsForwarded(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		standard(t, w, r, c, "2025-06-18")
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":9}}`)

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	header(t, find(t, f.recorded(), http.MethodPost, "notifications/cancelled"), "Mcp-Session-Id", "sess-1")
}

// TestEventStreamAnswer: an SSE answer becomes one line per message event; comments, the
// empty priming event and other event types are not forwarded, and a message split over
// several data lines is still one line.
func TestEventStreamAnswer(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		stream(t, w,
			": keep-alive\n\n",
			"id: ev-0\ndata:\n\n",
			"event: message\nid: ev-1\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\n"+
				"data: \"params\":{\"progress\":1}}\n\n",
			"event: other\ndata: {\"ignored\":true}\n\n",
			"id: ev-2\r\ndata: {\"jsonrpc\":\"2.0\",\"id\":"+string(c.ID)+",\"result\":{\"content\":[]}}\r\n\r\n",
		)
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slowish"}}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","method":"notifications/progress", "params":{"progress":1}}` {
		t.Fatalf("progress line = %q", line)
	}

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":7,"result":{"content":[]}}` {
		t.Fatalf("answer line = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}
}

// TestEventStreamResumed: a POST stream that ends before the answer is resumed with GET
// and Last-Event-ID, after the retry delay the server set.
func TestEventStreamResumed(t *testing.T) {
	t.Parallel()

	const (
		progress = `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`
		answer   = `{"jsonrpc":"2.0","id":8,"result":{}}`
	)

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ call) {
		if r.Method == http.MethodPost {
			stream(t, w, "retry: 10\nid: r-1\ndata: "+progress+"\n\n")

			return
		}

		stream(t, w, "id: r-2\ndata: "+answer+"\n\n")
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"long"}}`)

	if line := r.recv(); line != progress {
		t.Fatalf("first line = %q", line)
	}

	if line := r.recv(); line != answer {
		t.Fatalf("resumed line = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	resumed := find(t, f.recorded(), http.MethodGet, "")
	header(t, resumed, "Last-Event-ID", "r-1")
	header(t, resumed, "Accept", "text/event-stream")
	header(t, resumed, "Authorization", "Bearer tok")
}

// TestSlowCallDoesNotBlockFastCall: requests run concurrently, so a fast call sent after a
// slow one is answered first.
func TestSlowCallDoesNotBlockFastCall(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if c.Params.Name == "slow" {
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}

		respond(t, w, c.ID, `{"tool":"`+c.Params.Name+`"}`)
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`)
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fast"}}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":2,"result":{"tool":"fast"}}` {
		t.Fatalf("first answer = %q, want the fast call's", line)
	}

	close(release)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":1,"result":{"tool":"slow"}}` {
		t.Fatalf("second answer = %q, want the slow call's", line)
	}
}

// TestUnauthorizedRenewsOnce: a 401 asks the token source for a fresh credential once and
// retries the message with it.
func TestUnauthorizedRenewsOnce(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		respond(t, w, c.ID, `{"tools":[]}`)
	})

	var renewals atomic.Int64

	r := start(t, f, func(_ context.Context, rejected uint64) (mcpbridge.Credential, error) {
		if rejected != 0 {
			renewals.Add(1)

			return mcpbridge.Credential{Token: "fresh", Generation: 2}, nil
		}

		return mcpbridge.Credential{Token: "stale", Generation: 1}, nil
	})

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}` {
		t.Fatalf("answer = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	if got := renewals.Load(); got != 1 {
		t.Fatalf("renewals = %d, want 1", got)
	}

	if posts := len(f.recorded()); posts != 2 {
		t.Fatalf("POSTs = %d, want 2", posts)
	}
}

// TestPersistentUnauthorizedAnswersFixedError: when the renewed credential is refused too,
// the request gets the fixed JSON-RPC error, never the server's body, and nothing more is
// retried.
func TestPersistentUnauthorizedAnswersFixedError(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ call) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)

		if _, err := io.WriteString(w, `{"error":"server-body-detail"}`); err != nil {
			t.Errorf("writing the body: %v", err)
		}
	})

	var renewals atomic.Int64

	r := start(t, f, func(_ context.Context, rejected uint64) (mcpbridge.Credential, error) {
		if rejected != 0 {
			renewals.Add(1)
		}

		return mcpbridge.Credential{Token: "tok", Generation: 1}, nil
	})

	r.send(`{"jsonrpc":"2.0","id":"a-3","method":"tools/call","params":{"name":"x"}}`)

	line := r.recv()
	resp := decodeError(t, line)

	const want = "hepos refused the credential; run `hep install` again or check `hep status`"
	if string(resp.ID) != `"a-3"` || resp.Error.Code != -32001 || resp.Error.Message != want {
		t.Fatalf("error = %q", line)
	}

	if strings.Contains(line, "server-body") {
		t.Fatalf("the server's body reached the harness: %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	if renewals.Load() != 1 || len(f.recorded()) != 2 {
		t.Fatalf("renewals = %d, requests = %d; want 1 and 2", renewals.Load(), len(f.recorded()))
	}
}

// TestSessionExpiry: a 404 for a message carrying the session answers the request with an
// error and ends Serve with ErrSessionExpired, without a DELETE.
func TestSessionExpiry(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if !standard(t, w, r, c, "2025-06-18") {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"x"}}`)

	if resp := decodeError(t, r.recv()); string(resp.ID) != "2" || resp.Error.Code != -32000 {
		t.Fatalf("error = %+v", resp)
	}

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrSessionExpired) {
		t.Fatalf("Serve = %v, want ErrSessionExpired", err)
	}

	for _, req := range f.recorded() {
		if req.method == http.MethodDelete {
			t.Fatal("DELETE sent for an expired session")
		}
	}
}

// TestSessionExpiryOnResume: a 404 to the GET that resumes a request's stream within the
// session expires it as a POST's does: the request gets the error and Serve ends with
// ErrSessionExpired, without a DELETE.
func TestSessionExpiryOnResume(t *testing.T) {
	t.Parallel()

	const progress = `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case c.Method == "tools/call":
			stream(t, w, "id: e-1\ndata: "+progress+"\n\n")
		default:
			standard(t, w, r, c, "2025-06-18")
		}
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"x"}}`)

	if line := r.recv(); line != progress {
		t.Fatalf("first line = %q", line)
	}

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "2" || !strings.Contains(resp.Error.Message, "session expired") {
		t.Fatalf("error = %+v", resp)
	}

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrSessionExpired) {
		t.Fatalf("Serve = %v, want ErrSessionExpired", err)
	}

	all := f.recorded()
	header(t, find(t, all, http.MethodGet, ""), "Mcp-Session-Id", "sess-1")

	for _, req := range all {
		if req.method == http.MethodDelete {
			t.Fatal("DELETE sent for an expired session")
		}
	}
}

// TestSessionExpiryOnStandaloneStream: a 404 to the standalone stream's GET within the
// session ends Serve with ErrSessionExpired.
func TestSessionExpiryOnStandaloneStream(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		standard(t, w, r, c, "2025-11-25")
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r.recv()
	r.send(initialized)

	if err := r.wait(); !errors.Is(err, mcpbridge.ErrSessionExpired) {
		t.Fatalf("Serve = %v, want ErrSessionExpired", err)
	}
}

// TestPayloadsForwardedByteForByte: integers beyond float64 precision, number spellings,
// escapes and unknown fields survive both directions, as JSON and as SSE.
func TestPayloadsForwardedByteForByte(t *testing.T) {
	t.Parallel()

	const (
		request = `{"jsonrpc":"2.0", "id":5,"method":"tools/call","x-top":{"a":[1,2.50]},` +
			`"params":{"name":"big","arguments":{"n":9007199254740993,"e":1E+2,"s":"\u00e9\n"}}}`
		answer = `{"jsonrpc":"2.0","id":5,"result":{"n":9007199254740993,"weird":1.50,"u":"\u00e9"},"x-extra":null}`
		viaSSE = `{"jsonrpc":"2.0","id":6,"result":{"n":-9007199254740993,"f":0.10000000000000000001}}`
	)

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		if string(c.ID) == "5" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")

			if _, err := io.WriteString(w, answer); err != nil {
				t.Errorf("writing the answer: %v", err)
			}

			return
		}

		stream(t, w, "data: "+viaSSE+"\n\n")
	})
	r := start(t, f, staticToken("tok"))

	r.send(request)

	if line := r.recv(); line != answer {
		t.Fatalf("JSON answer = %q, want %q", line, answer)
	}

	r.send(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"big"}}`)

	if line := r.recv(); line != viaSSE {
		t.Fatalf("SSE answer = %q, want %q", line, viaSSE)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	forwarded := false

	for _, req := range f.recorded() {
		if strings.Contains(string(req.body), `"id":5`) {
			forwarded = true

			if string(req.body) != request {
				t.Fatalf("POSTed body = %q, want %q", req.body, request)
			}
		}
	}

	if !forwarded {
		t.Fatal("the request was not POSTed")
	}
}

// TestStandaloneStreamForwarded: once a session of a protocol with a standalone stream is
// initialized, the bridge opens it with GET and forwards its messages.
func TestStandaloneStreamForwarded(t *testing.T) {
	t.Parallel()

	const listChanged = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if r.Method != http.MethodGet {
			standard(t, w, r, c, "2025-11-25")

			return
		}

		stream(t, w, "id: g-1\ndata: "+listChanged+"\n\n")
		<-r.Context().Done()
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r.recv()
	r.send(initialized)

	if line := r.recv(); line != listChanged {
		t.Fatalf("standalone stream line = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	all := f.recorded()
	listen := find(t, all, http.MethodGet, "")
	header(t, listen, "Accept", "text/event-stream")
	header(t, listen, "Mcp-Session-Id", "sess-1")
	header(t, listen, "Mcp-Protocol-Version", "2025-11-25")
	header(t, listen, "Authorization", "Bearer tok")
	header(t, find(t, all, http.MethodDelete, ""), "Mcp-Session-Id", "sess-1")
}

// TestOversizedLineRefused: a line over 4 MiB is answered with an error, not forwarded, and
// the bridge keeps serving.
func TestOversizedLineRefused(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		respond(t, w, c.ID, `{}`)
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"x","arguments":{"blob":"` +
		strings.Repeat("a", 4<<20) + `"}}}`)

	if resp := decodeError(t, r.recv()); string(resp.ID) != "9" || resp.Error.Code != -32600 {
		t.Fatalf("error = %+v", resp)
	}

	r.send(`{"jsonrpc":"2.0","id":10,"method":"ping"}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":10,"result":{}}` {
		t.Fatalf("answer after the refusal = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	if all := f.recorded(); len(all) != 1 {
		t.Fatalf("requests = %d, want only the ping", len(all))
	}
}

// TestLogNeverShowsSecrets: across answers, HTTP failures, credential refusals and streams
// cut short, the log names methods and status codes but never the credential, tool
// arguments, results or server bodies.
func TestLogNeverShowsSecrets(t *testing.T) {
	t.Parallel()

	const (
		token  = "tok-SECRET-0d1e"
		arg    = "ARG-SECRET-77"
		result = "RESULT-SECRET-42"
		body   = "BODY-SECRET-13"
	)

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		switch c.Params.Name {
		case "ok":
			respond(t, w, c.ID, `{"content":[{"type":"text","text":"`+result+`"}]}`)
		case "broken":
			w.WriteHeader(http.StatusInternalServerError)

			if _, err := io.WriteString(w, body); err != nil {
				t.Errorf("writing the body: %v", err)
			}
		case "locked":
			w.WriteHeader(http.StatusForbidden)

			if _, err := io.WriteString(w, body); err != nil {
				t.Errorf("writing the body: %v", err)
			}
		case "cut":
			stream(
				t,
				w,
				`data: {"jsonrpc":"2.0","method":"notifications/message","params":{"data":"`+result+`"}}`+"\n\n",
			)
		default:
			standard(t, w, r, c, "2025-06-18")
		}
	})
	r := start(t, f, staticToken(token))

	for i, name := range []string{"ok", "broken", "locked", "cut"} {
		r.send(`{"jsonrpc":"2.0","id":` + strconv.Itoa(i+1) + `,"method":"tools/call","params":{"name":"` + name +
			`","arguments":{"q":"` + arg + `"}}}`)
	}

	var lines []string
	for range 5 {
		lines = append(lines, r.recv())
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	output := strings.Join(lines, "\n")
	if !strings.Contains(output, "hepos answered HTTP 500") || strings.Contains(output, body) {
		t.Fatalf("harness output = %q", output)
	}

	log := r.log.String()
	for _, want := range []string{"tools/call", "HTTP 500", "HTTP 403", "closed the stream"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}

	for _, secret := range []string{token, arg, result, body} {
		if strings.Contains(log, secret) {
			t.Errorf("log shows %q:\n%s", secret, log)
		}
	}
}

// modernMeta is the request metadata of protocol 2026-07-28.
const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}`

// TestParamHeaders: a tools/list answer teaches the bridge which tool arguments are mirrored
// into Mcp-Param headers (encoded as the spec says) and loses the tools whose x-mcp-header
// annotations are invalid; Mcp-Name is encoded the same way.
func TestParamHeaders(t *testing.T) {
	t.Parallel()

	const tools = `{"tools":[` +
		`{"name":"execute_sql","inputSchema":{"type":"object","properties":{` +
		`"region":{"type":"string","x-mcp-header":"Region"},` +
		`"opts":{"type":"object","properties":{"greeting":{"type":"string","x-mcp-header":"Greeting"},` +
		`"limit":{"type":"integer","x-mcp-header":"Limit"},"dry":{"type":"boolean","x-mcp-header":"Dry"}}},` +
		`"query":{"type":"string"}}}},` +
		`{"name":"bad_items","inputSchema":{"type":"object","properties":{"list":{"type":"array",` +
		`"items":{"type":"string","x-mcp-header":"Item"}}}}},` +
		`{"name":"bad_twice","inputSchema":{"type":"object","properties":{` +
		`"a":{"type":"string","x-mcp-header":"Same"},"b":{"type":"string","x-mcp-header":"same"}}}},` +
		`{"name":"bad_number","inputSchema":{"type":"object","properties":{` +
		`"n":{"type":"number","x-mcp-header":"N"}}}},` +
		`{"name":"wörld","inputSchema":{"type":"object"}}]}`

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		if c.Method == "tools/list" {
			respond(t, w, c.ID, tools)

			return
		}

		respond(t, w, c.ID, `{}`)
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`)

	listed := r.recv()
	for _, name := range []string{"bad_items", "bad_twice", "bad_number"} {
		if strings.Contains(listed, name) {
			t.Fatalf("tools/list kept the invalid tool %s: %s", name, listed)
		}
	}

	if !strings.Contains(listed, `"execute_sql"`) || !strings.Contains(listed, `"id":1`) {
		t.Fatalf("tools/list answer = %s", listed)
	}

	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"execute_sql","arguments":{` +
		`"region":"us-west1","query":"SELECT 1","opts":{"greeting":"Hello, 世界","limit":42.0,"dry":true}},` +
		modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"execute_sql","arguments":{` +
		`"region":"=?base64?literal?=","opts":{"greeting":null}},` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"wörld",` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"execute_sql","arguments":{` +
		`"region":"","opts":{"dry":false,"limit":-7}},` + modernMeta + `}}`)
	r.recv()

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	byID := map[string]recorded{}

	for _, req := range f.recorded() {
		if req.rpc != "tools/call" {
			continue
		}

		var c call
		if err := sonic.Unmarshal(req.body, &c); err != nil {
			t.Fatal(err)
		}

		byID[string(c.ID)] = req
	}

	if len(byID) != 4 {
		t.Fatalf("tools/call requests = %d", len(byID))
	}

	full := byID["2"]
	header(t, full, "Mcp-Param-Region", "us-west1")
	header(t, full, "Mcp-Param-Greeting", "=?base64?SGVsbG8sIOS4lueVjA==?=")
	header(t, full, "Mcp-Param-Limit", "42")
	header(t, full, "Mcp-Param-Dry", "true")
	header(t, full, "Mcp-Name", "execute_sql")

	partial := byID["3"]
	header(t, partial, "Mcp-Param-Region", "=?base64?PT9iYXNlNjQ/bGl0ZXJhbD89?=")

	if _, ok := partial.header["Mcp-Param-Greeting"]; ok {
		t.Error("a null argument was sent as a header")
	}

	header(t, byID["4"], "Mcp-Name", "=?base64?d8O2cmxk?=")

	// An empty string is present, so its header is too, encoded: an empty header reads as
	// a missing one.
	header(t, byID["5"], "Mcp-Param-Region", "=?base64??=")

	bindings := map[string][]string{
		"Region": {"region"}, "Greeting": {"opts", "greeting"}, "Limit": {"opts", "limit"}, "Dry": {"opts", "dry"},
	}

	for _, id := range []string{"2", "3", "5"} {
		if err := sdkValidate(byID[id], bindings); err != nil {
			t.Errorf("request %s: hepm would refuse it: %v", id, err)
		}
	}
}

// sdkValidate mirrors the MCP Go SDK's validateParamHeaders, which hepm runs: an argument
// present and not null needs a non-empty header whose (decoded) value equals it; an absent
// or null one must have none.
func sdkValidate(req recorded, bindings map[string][]string) error {
	var body struct {
		Params struct {
			Arguments map[string]json.RawMessage `json:"arguments"`
		} `json:"params"`
	}

	if err := sonic.Unmarshal(req.body, &body); err != nil {
		return err
	}

	for name, path := range bindings {
		value := req.header.Get("Mcp-Param-" + name)

		raw, found := lookupArgument(body.Params.Arguments, path)
		if !found || string(raw) == "null" {
			if value != "" {
				return errors.New("a header for an absent argument: " + name)
			}

			continue
		}

		if value == "" {
			return errors.New("missing header " + name)
		}

		if encoded, ok := strings.CutPrefix(value, "=?base64?"); ok {
			if encoded, ok = strings.CutSuffix(encoded, "?="); ok {
				decoded, err := base64.StdEncoding.DecodeString(encoded)
				if err != nil {
					return err
				}

				value = string(decoded)
			}
		}

		var arg any
		if err := sonic.Unmarshal(raw, &arg); err != nil {
			return err
		}

		switch v := arg.(type) {
		case string:
			if value != v {
				return errors.New("header " + name + " does not match")
			}
		case bool:
			if value != strconv.FormatBool(v) {
				return errors.New("header " + name + " does not match")
			}
		case float64:
			n, err := strconv.ParseFloat(value, 64)
			if err != nil || v != math.Trunc(v) || math.Abs(v) > 1<<53-1 || n != v {
				return errors.New("header " + name + " does not match")
			}
		default:
			return errors.New("argument " + name + " is not a primitive")
		}
	}

	return nil
}

func lookupArgument(args map[string]json.RawMessage, path []string) (json.RawMessage, bool) {
	current, ok := args[path[0]]

	for _, part := range path[1:] {
		var object map[string]json.RawMessage
		if !ok || sonic.Unmarshal(current, &object) != nil {
			return nil, false
		}

		current, ok = object[part]
	}

	return current, ok
}

// rotatingToken is a token source that hands out "old" (generation 1) until it is asked
// to renew, then "new" (generation 2).
func rotatingToken() mcpbridge.TokenSource {
	var renewed atomic.Bool

	return func(_ context.Context, rejected uint64) (mcpbridge.Credential, error) {
		if rejected != 0 {
			renewed.Store(true)
		}

		if renewed.Load() {
			return mcpbridge.Credential{Token: "new", Generation: 2}, nil
		}

		return mcpbridge.Credential{Token: "old", Generation: 1}, nil
	}
}

// TestParamHeadersFollowTheCredential: annotations learnt with one credential are not used
// once the token source renews to another: the call that hit the 401 is not retried blind
// but answered with an error asking for a new tools/list, which teaches them again.
func TestParamHeadersFollowTheCredential(t *testing.T) {
	t.Parallel()

	const tools = `{"tools":[{"name":"q","inputSchema":{"type":"object","properties":{` +
		`"region":{"type":"string","x-mcp-header":"Region"}}}}]}`

	var rotated atomic.Bool

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if rotated.Load() && r.Header.Get("Authorization") == "Bearer old" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		if c.Method == "tools/list" {
			respond(t, w, c.ID, tools)

			return
		}

		respond(t, w, c.ID, `{}`)
	})
	r := start(t, f, rotatingToken())

	const qCall = `,"method":"tools/call","params":{"name":"q","arguments":{"region":"eu"},` + modernMeta + `}}`

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":2` + qCall)
	r.recv()

	rotated.Store(true)

	r.send(`{"jsonrpc":"2.0","id":3` + qCall)

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "3" || !strings.Contains(resp.Error.Message, "list the tools") {
		t.Fatalf("error = %+v", resp)
	}

	r.send(`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":5` + qCall)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":5,"result":{}}` {
		t.Fatalf("answer after listing again = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	var regions []string

	for _, req := range f.recorded() {
		if req.rpc == "tools/call" {
			regions = append(regions, req.header.Get("Authorization")+" "+req.header.Get("Mcp-Param-Region"))
		}
	}

	want := []string{"Bearer old eu", "Bearer old eu", "Bearer new eu"}
	if strings.Join(regions, "|") != strings.Join(want, "|") {
		t.Fatalf("tools/call headers = %q, want %q", regions, want)
	}
}

// TestUnannotatedToolFollowsTheCredential: a tool listed without annotations under the
// old credential is not called blind under the new one either: its schema may have them now.
func TestUnannotatedToolFollowsTheCredential(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		switch {
		case c.Method == "tools/list":
			respond(t, w, c.ID, `{"tools":[{"name":"plain","inputSchema":{"type":"object"}}]}`)
		case r.Header.Get("Authorization") == "Bearer old":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			respond(t, w, c.ID, `{}`)
		}
	})
	r := start(t, f, rotatingToken())

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"plain",` + modernMeta + `}}`)

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "2" || !strings.Contains(resp.Error.Message, "list the tools") {
		t.Fatalf("error = %+v", resp)
	}
}

// TestGenerationComesFromTheTokenSource: a request still carrying the old credential after
// the new one was published does not make the new one's annotations stale: generations are
// the token source's, not the order the bridge sees keys in.
func TestGenerationComesFromTheTokenSource(t *testing.T) {
	t.Parallel()

	const tools = `{"tools":[{"name":"q","inputSchema":{"type":"object","properties":{` +
		`"region":{"type":"string","x-mcp-header":"Region"}}}}]}`

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		if c.Method == "tools/list" {
			respond(t, w, c.ID, tools)

			return
		}

		respond(t, w, c.ID, `{}`)
	})

	// Each request takes the next credential: the list and the call the new one, a ping in
	// between the old one (read before the new key was published).
	queue := []mcpbridge.Credential{
		{Token: "new", Generation: 2}, {Token: "old", Generation: 1}, {Token: "new", Generation: 2},
	}

	var next atomic.Int64

	r := start(t, f, func(context.Context, uint64) (mcpbridge.Credential, error) {
		return queue[min(int(next.Add(1))-1, len(queue)-1)], nil
	})

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":2,"method":"ping","params":{` + modernMeta + `}}`)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"q","arguments":{"region":"eu"},` +
		modernMeta + `}}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":3,"result":{}}` {
		t.Fatalf("answer = %q", line)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	header(t, find(t, f.recorded(), http.MethodPost, "tools/call"), "Mcp-Param-Region", "eu")
}

// TestOldToolsListIsIgnored: a tools/list answered with the old credential that arrives
// after the new credential's list changes nothing: the calls use the new annotations.
func TestOldToolsListIsIgnored(t *testing.T) {
	t.Parallel()

	tools := func(header string) string {
		return `{"tools":[{"name":"q","inputSchema":{"type":"object","properties":{` +
			`"region":{"type":"string","x-mcp-header":"` + header + `"}}}}]}`
	}

	listing, release := make(chan struct{}), make(chan struct{})
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		old := r.Header.Get("Authorization") == "Bearer old"

		switch {
		case c.Method == "tools/list" && old:
			close(listing)
			<-release
			respond(t, w, c.ID, tools("Old"))
		case c.Method == "tools/list":
			respond(t, w, c.ID, tools("New"))
		case old:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			respond(t, w, c.ID, `{}`)
		}
	})
	r := start(t, f, rotatingToken())

	const qCall = `,"method":"tools/call","params":{"name":"q","arguments":{"region":"eu"},` + modernMeta + `}}`

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`)
	<-listing

	// Renews the credential: the old key gets a 401.
	r.send(`{"jsonrpc":"2.0","id":2` + qCall)
	r.recv()
	r.send(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{` + modernMeta + `}}`)
	r.recv()

	close(release)

	if line := r.recv(); !strings.Contains(line, `"Old"`) {
		t.Fatalf("the old list = %q", line)
	}

	r.send(`{"jsonrpc":"2.0","id":4` + qCall)
	r.recv()

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	var last recorded

	for _, req := range f.recorded() {
		if req.rpc == "tools/call" {
			last = req
		}
	}

	header(t, last, "Mcp-Param-New", "eu")
	header(t, last, "Mcp-Param-Old", "")
}

// TestParamTooLargeFails: an argument whose encoded header would be over 8 KiB fails its
// call with an error instead of going without the header; nothing is sent.
func TestParamTooLargeFails(t *testing.T) {
	t.Parallel()

	const tools = `{"tools":[{"name":"q","inputSchema":{"type":"object","properties":{` +
		`"region":{"type":"string","x-mcp-header":"Region"}}}}]}`

	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c call) {
		if c.Method == "tools/list" {
			respond(t, w, c.ID, tools)

			return
		}

		respond(t, w, c.ID, `{}`)
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`)
	r.recv()

	// 7000 bytes as text, over 8 KiB once Base64-encoded.
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"q","arguments":{"region":"` +
		strings.Repeat("é", 3500) + `"},` + modernMeta + `}}`)

	if resp := decodeError(t, r.recv()); string(resp.ID) != "2" || resp.Error.Code != -32600 ||
		!strings.Contains(resp.Error.Message, "8 KiB") {
		t.Fatalf("error = %+v", resp)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	for _, req := range f.recorded() {
		if req.rpc == "tools/call" {
			t.Fatal("the call was sent without its header")
		}
	}
}

// TestStandaloneStreamWithoutCursorReconnects: when the standalone stream's last event had
// an id too long to keep, the stream reconnects without Last-Event-ID instead of stopping.
func TestStandaloneStreamWithoutCursorReconnects(t *testing.T) {
	t.Parallel()

	const (
		first  = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`
		second = `{"jsonrpc":"2.0","method":"notifications/resources/list_changed"}`
	)

	var gets atomic.Int64

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if r.Method != http.MethodGet {
			standard(t, w, r, c, "2025-11-25")

			return
		}

		if gets.Add(1) == 1 {
			stream(t, w, "id: "+strings.Repeat("g", 2<<10)+"\ndata: "+first+"\n\n")

			return
		}

		stream(t, w, "id: g-2\ndata: "+second+"\n\n")
		<-r.Context().Done()
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	r.recv()
	r.send(initialized)

	for _, want := range []string{first, second} {
		if line := r.recv(); line != want {
			t.Fatalf("standalone stream line = %q, want %q", line, want)
		}
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	var resumed []string

	for _, req := range f.recorded() {
		if req.method == http.MethodGet {
			resumed = append(resumed, req.header.Get("Last-Event-ID"))
		}
	}

	if len(resumed) < 2 || resumed[1] != "" {
		t.Fatalf("the reconnect sent Last-Event-ID %q", resumed)
	}
}

// TestUnresumableStream: a stream whose last delivered event had an id too long to keep is
// not resumed from the id before it (that would repeat the event); the request gets an
// error instead.
func TestUnresumableStream(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ call) {
		if r.Method != http.MethodPost {
			t.Error("the stream was resumed")
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		stream(t, w,
			"id: u-1\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"n\":1}}\n\n",
			"id: "+strings.Repeat("u", 2<<10)+
				"\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"n\":2}}\n\n")
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"x"}}`)

	for _, n := range []string{`"n":1`, `"n":2`} {
		if line := r.recv(); !strings.Contains(line, n) {
			t.Fatalf("progress line = %q, want %s", line, n)
		}
	}

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "9" || !strings.Contains(resp.Error.Message, "cannot be resumed") {
		t.Fatalf("error = %+v", resp)
	}
}

// TestCancelMatchesTheIDsValue: a cancellation names a request by its id's value, not its
// spelling (7.0 is 7), and only once the request is answered is the id free again: a
// cancellation after the answer is dropped, and a new request with the id can be cancelled.
func TestCancelMatchesTheIDsValue(t *testing.T) {
	t.Parallel()

	arrived, cancelled := make(chan string, 4), make(chan string, 4)
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if c.Params.Name != "slow" {
			respond(t, w, c.ID, `{}`)

			return
		}

		stream(t, w, ": open\n\n")

		arrived <- string(c.ID)

		<-r.Context().Done()

		cancelled <- string(c.ID)
	})
	r := start(t, f, staticToken("tok"))

	next := func(ch <-chan string, what string) string {
		t.Helper()

		select {
		case id := <-ch:
			return id
		case <-time.After(waitLimit):
			t.Fatalf("no %s", what)
		}

		return ""
	}

	r.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"fast",` + modernMeta + `}}`)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":7,"result":{}}` {
		t.Fatalf("answer = %q", line)
	}

	// Answered: this cancellation has nothing to cancel and is not sent.
	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7,` + modernMeta + `}}`)

	r.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slow",` + modernMeta + `}}`)
	r.send(`{"jsonrpc":"2.0","id":"7","method":"tools/call","params":{"name":"slow",` + modernMeta + `}}`)

	both := map[string]bool{next(arrived, "arrival"): true, next(arrived, "arrival"): true}
	if !both["7"] || !both[`"7"`] {
		t.Fatalf("arrived = %v", both)
	}

	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7.0,` + modernMeta + `}}`)

	if id := next(cancelled, "cancellation"); id != "7" {
		t.Fatalf("cancelled the request %s, want the one with the number id", id)
	}

	r.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"7",` + modernMeta + `}}`)

	if id := next(cancelled, "cancellation"); id != `"7"` {
		t.Fatalf("cancelled the request %s, want the one with the string id", id)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	for _, req := range f.recorded() {
		if req.rpc == "notifications/cancelled" {
			t.Fatal("a cancellation was POSTed")
		}
	}
}

// TestOversizedEventIsNotResumed: a stream with an event over 16 MiB is closed at once,
// the request gets the size error, and the stream is not resumed.
func TestOversizedEventIsNotResumed(t *testing.T) {
	t.Parallel()

	f := newFake(t, func(w http.ResponseWriter, r *http.Request, _ call) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		stream(t, w, "id: o-1\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n",
			"data: \""+strings.Repeat("x", 17<<20)+"\"\n\n")
	})
	r := start(t, f, staticToken("tok"))

	r.send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"big"}}`)
	r.recv()

	resp := decodeError(t, r.recv())
	if string(resp.ID) != "5" || !strings.Contains(resp.Error.Message, "16 MiB") {
		t.Fatalf("error = %+v", resp)
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	for _, req := range f.recorded() {
		if req.method == http.MethodGet {
			t.Fatal("the refused stream was resumed")
		}
	}
}

// TestInputEndEndsStreams: when the harness's input ends, a subscriptions/listen stream
// ends at once, while a finite call still answers within the grace.
func TestInputEndEndsStreams(t *testing.T) {
	t.Parallel()

	listening, release := make(chan struct{}), make(chan struct{})
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c call) {
		if c.Method == "subscriptions/listen" {
			stream(t, w, ": open\n\n")
			close(listening)
			<-r.Context().Done()

			return
		}

		<-release
		respond(t, w, c.ID, `{}`)
	})
	r := startWith(t, f, staticToken("tok"), func(cfg *mcpbridge.Config) { cfg.ShutdownGrace = time.Minute })

	r.send(`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{` + modernMeta + `}}`)
	<-listening
	r.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"x",` + modernMeta + `}}`)

	if err := r.stdin.Close(); err != nil {
		t.Fatal(err)
	}

	close(release)

	if line := r.recv(); line != `{"jsonrpc":"2.0","id":2,"result":{}}` {
		t.Fatalf("answer after the input ended = %q", line)
	}

	if err := r.wait(); err != nil {
		t.Fatalf("Serve = %v", err)
	}
}

// TestInputEndGraceCancelsCalls: a call still running when the grace after the input's end
// is over is cancelled, and Serve returns.
func TestInputEndGraceCancelsCalls(t *testing.T) {
	t.Parallel()

	cancelled := make(chan struct{})
	f := newFake(t, func(_ http.ResponseWriter, r *http.Request, _ call) {
		<-r.Context().Done()
		close(cancelled)
	})
	r := startWith(t, f, staticToken("tok"), func(cfg *mcpbridge.Config) {
		cfg.ShutdownGrace = 50 * time.Millisecond
	})

	r.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"stuck"}}`)

	select {
	case <-f.requests:
	case <-time.After(waitLimit):
		t.Fatal("the call did not reach hepos")
	}

	if err := r.finish(); err != nil {
		t.Fatalf("Serve = %v", err)
	}

	select {
	case <-cancelled:
	case <-time.After(waitLimit):
		t.Fatal("the call was not cancelled")
	}
}
