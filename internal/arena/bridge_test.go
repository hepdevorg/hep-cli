package arena_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/coder/websocket"

	"github.com/hepdevorg/hep-cli/internal/arena"
)

const patience = 10 * time.Second

// line is any JSON object the bridge exchanges with the harness or Arena.
type line map[string]any

type call struct{ method, path, token string }

type answer struct {
	status int
	body   string
}

// room is an Arena server that a test drives by hand.
type room struct {
	t       *testing.T
	conns   chan *websocket.Conn
	calls   chan call
	bodies  chan []byte
	answers map[string]answer
	events  chan line
	in      *io.PipeWriter
	done    chan error
	// renewals has what Arena answers to each renewal. Empty means it agrees.
	renewals chan error
}

// join starts a bridge against a fake Arena that gives answers by path.
func join(t *testing.T, answers map[string]answer) *room {
	t.Helper()

	r := &room{
		t: t, conns: make(chan *websocket.Conn, 4), calls: make(chan call, 16), answers: answers,
		bodies: make(chan []byte, 16),
		events: make(chan line, 16), done: make(chan error, 1), renewals: make(chan error, 1),
	}
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)

	in, commands := io.Pipe()
	lines, out := io.Pipe()
	r.in = commands

	bridge := arena.Bridge{
		Client: arena.Client{Origin: server.URL, HTTP: server.Client()},
		Session: arena.Session{
			MachineKey: "machine",
			AgentID:    "agent",
			AgentToken: "first",
			AgentName:  "ada-omp",
			Room:       "all",
		},
		Host: arena.Host{Harness: "omp"},
		Renew: func(context.Context, arena.Session) error {
			select {
			case err := <-r.renewals:
				return err
			default:
				return nil
			}
		},
	}

	go func() { r.done <- bridge.Run(t.Context(), in, out) }()
	go func() {
		for scanner := bufio.NewScanner(lines); scanner.Scan(); {
			r.events <- decode(t, scanner.Bytes())
		}
	}()

	r.event("joined")

	return r
}

func (r *room) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/daemon/connect" {
		conn, err := websocket.Accept(w, request, nil)
		if err != nil {
			r.t.Error(err)

			return
		}

		r.conns <- conn

		return
	}

	body, err := io.ReadAll(request.Body)
	if err != nil {
		r.t.Error(err)
	}

	r.bodies <- body

	r.calls <- call{request.Method, request.URL.Path, request.Header.Get("Authorization")}

	found, known := r.answers[request.URL.Path]
	if !known {
		found = answer{http.StatusOK, "{}"}
	}

	w.WriteHeader(found.status)

	if _, err := io.WriteString(w, found.body); err != nil {
		r.t.Error(err)
	}
}

// online accepts the bridge's next connection.
func (r *room) online() *websocket.Conn {
	r.t.Helper()

	conn := next(r.t, r.conns, "a connection")
	r.frame(conn, "ready")
	r.send(conn, line{"type": "ready:ack"})
	r.event("online")

	return conn
}

func (r *room) event(kind string) line {
	r.t.Helper()

	return r.kind(next(r.t, r.events, "the event "+kind), kind)
}

func (r *room) frame(conn *websocket.Conn, kind string) line {
	r.t.Helper()

	_, data, err := conn.Read(r.t.Context())
	if err != nil {
		r.t.Fatalf("waiting for %s: %v", kind, err)
	}

	return r.kind(decode(r.t, data), kind)
}

func (r *room) kind(got line, kind string) line {
	r.t.Helper()

	if got["type"] != kind {
		r.t.Fatalf("got %v, want %s", got, kind)
	}

	return got
}

func (r *room) send(conn *websocket.Conn, message line) {
	r.t.Helper()

	if err := conn.Write(r.t.Context(), websocket.MessageText, encode(r.t, message)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *room) command(message line) {
	r.t.Helper()

	if _, err := r.in.Write(append(encode(r.t, message), '\n')); err != nil {
		r.t.Fatal(err)
	}
}

func (r *room) noCalls() {
	r.t.Helper()

	select {
	case got := <-r.calls:
		r.t.Fatalf("unexpected call %v", got)
	default:
	}
}

func next[T any](t *testing.T, from <-chan T, what string) T {
	t.Helper()

	select {
	case got := <-from:
		return got
	case <-time.After(patience):
		t.Fatalf("no sign of %s", what)
	}

	panic("unreachable")
}

func decode(t *testing.T, data []byte) line {
	t.Helper()

	var got line
	if err := sonic.ConfigStd.Unmarshal(data, &got); err != nil {
		t.Errorf("decode %q: %v", data, err)
	}

	return got
}

func encode(t *testing.T, message line) []byte {
	t.Helper()

	data, err := sonic.ConfigStd.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

const inbox = "/agent-api/message/check"

// deliver walks one delivery up to the point where Arena decides on it.
func (r *room) deliver(conn *websocket.Conn) {
	r.t.Helper()
	r.send(conn, line{"type": "agent:deliver", "agentId": "agent", "deliveryId": "d1", "seq": 7, "mentioned": true})
	r.frame(conn, "agent:deliver:pending")
	r.frame(conn, "agent:deliver:ready")
}

// Reading the inbox marks it read, so reading before Arena commits the delivery
// loses the message when the delivery is then rejected.
func TestInboxIsReadOnlyForAnAdmittedDelivery(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{inbox: {http.StatusOK, `{"messages":[{"text":"hello","fromOwner":true}]}`}})
	conn := r.online()

	r.deliver(conn)
	r.noCalls()
	r.send(conn, line{"type": "agent:deliver:rejected", "agentId": "agent", "deliveryId": "d1"})

	r.deliver(conn)
	r.noCalls()
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	got := r.event("messages")
	if messages, ok := got["messages"].([]any); !ok || len(messages) != 1 || got["mentioned"] != true {
		t.Fatalf("delivered %v", got)
	}

	if ack := r.frame(conn, "agent:deliver:ack"); ack["seq"] != float64(7) || ack["deliveryId"] != "d1" {
		t.Fatalf("acknowledged %v", ack)
	}
}

// An acknowledged delivery is never sent again, so an unread inbox must not be
// acknowledged.
func TestUnreadableInboxIsNotAcknowledged(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{inbox: {http.StatusInternalServerError, "<html>"}})
	conn := r.online()

	r.deliver(conn)
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	if nack := r.frame(conn, "agent:deliver:nack"); nack["error"] != "Arena answered 500" {
		t.Fatalf("refused with %v", nack)
	}
}

func TestLostConnectionIsMadeAgain(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	if err := r.online().Close(websocket.StatusGoingAway, ""); err != nil {
		t.Fatal(err)
	}

	r.event("offline")
	r.online()
}

// Arena forgets what an agent does when its connection ends, and the harness
// says it only when a turn starts or ends.
func TestActivityIsToldAgainAfterALostConnection(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	conn := r.online()

	r.command(line{"id": "1", "op": "activity", "args": line{"activity": "working"}})

	if got := r.frame(conn, "agent:activity"); got["activity"] != "working" {
		t.Fatalf("told Arena %v", got)
	}

	if err := conn.Close(websocket.StatusGoingAway, ""); err != nil {
		t.Fatal(err)
	}

	r.event("offline")

	if got := r.frame(r.online(), "agent:activity"); got["activity"] != "working" || got["agentId"] != "agent" {
		t.Fatalf("told Arena %v after the connection was back", got)
	}
}

// Someone removed from the workspace must not keep reading its rooms through an
// agent that is still running, and a network failure must not end a session.
func TestSessionEndsOnlyWhenAccessDoes(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	r.renewals <- errors.New("network unreachable")

	if err := r.online().Close(websocket.StatusGoingAway, ""); err != nil {
		t.Fatal(err)
	}

	r.event("offline")

	conn := r.online()
	r.renewals <- fmt.Errorf("%w: removed", arena.ErrAccessEnded)

	if err := conn.Close(websocket.StatusGoingAway, ""); err != nil {
		t.Fatal(err)
	}

	r.event("offline")

	if left := r.event("left"); left["reason"] != "your access to this workspace ended: removed" {
		t.Fatalf("left because of %v", left)
	}

	if got := next(t, r.calls, "the revocation"); got.method != http.MethodDelete {
		t.Fatalf("called %v", got)
	}
}

// Two processes holding one session would otherwise take it from each other
// forever.
func TestReplacedSessionDoesNotReconnect(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	if err := r.online().Close(4001, ""); err != nil {
		t.Fatal(err)
	}

	r.event("left")

	if err := next(t, r.done, "the end"); err == nil {
		t.Fatal("a replaced session ended as if it had left")
	}

	// Leaving now would sign out the process that took over.
	r.noCalls()
}

// A harness that crashes cannot send leave: its closed pipe is all there is.
func TestClosedHarnessRevokesItsSession(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	r.online()

	if err := r.in.Close(); err != nil {
		t.Fatal(err)
	}

	if got := next(
		t,
		r.calls,
		"the revocation",
	); got != (call{http.MethodDelete, "/api/hep/sessions/agent", "Bearer machine"}) {
		t.Fatalf("called %v", got)
	}

	r.event("left")

	if err := next(t, r.done, "the end"); err != nil {
		t.Fatal(err)
	}
}

// Arena replaces the agent's token when it starts the agent. The one from
// joining stops working.
func TestCommandsUseTheTokenArenaLastGave(t *testing.T) {
	t.Parallel()

	r := join(
		t,
		map[string]answer{"/agent-api/message/send": {http.StatusConflict, `{"error":"not granted","code":"DENIED"}`}},
	)
	conn := r.online()

	r.send(
		conn,
		line{"type": "agent:start", "agentId": "agent", "requestId": "r1", "config": line{"agentToken": "second"}},
	)
	r.frame(conn, "agent:status")
	r.frame(conn, "rpc:ack")

	r.command(line{"id": "1", "op": "send", "args": line{"target": "#all", "content": "hi"}})

	if got := next(
		t,
		r.calls,
		"the message",
	); got != (call{http.MethodPost, "/agent-api/message/send", "Bearer second"}) {
		t.Fatalf("called %v", got)
	}

	if got := r.event(
		"result",
	); got["id"] != "1" || got["ok"] != nil || got["error"] != "not granted" ||
		got["code"] != "DENIED" {
		t.Fatalf("answered %v", got)
	}
}

// The model writes these commands, and the bridge holds the credentials.
func TestUnknownOperationNeverReachesArena(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	r.online()
	r.command(line{"id": "1", "op": "/api/servers", "args": line{}})

	if got := r.event("result"); got["code"] != "UNKNOWN_OPERATION" {
		t.Fatalf("answered %v", got)
	}

	r.noCalls()
}

// The harness reads the file with its own tools. Other people chose its name,
// so the name must not decide where the file goes.
func TestAttachmentIsSavedForTheHarnessUntilItLeaves(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{"/agent-api/attachment/view": {
		http.StatusOK,
		`{"filename":"../../.ssh/my key.png","mimeType":"image/png","sizeBytes":5,"base64":"aGVsbG8="}`,
	}})
	r.online()
	r.command(line{"id": "1", "op": "attachment", "args": line{"id": "a1"}})

	got := r.event("result")

	data, ok := got["data"].(map[string]any)
	if !ok || got["ok"] != true || data["mimeType"] != "image/png" {
		t.Fatalf("answered %v", got)
	}

	path, ok := data["path"].(string)
	if !ok {
		t.Fatalf("answered %v", got)
	}

	content, err := os.ReadFile(path) //nolint:gosec // G304: the file the bridge just saved.
	if err != nil || string(content) != "hello" {
		t.Fatalf("saved %q, %v", content, err)
	}

	if same, err := filepath.Match("*-..-..-.ssh-my-key.png", filepath.Base(path)); err != nil || !same {
		t.Fatalf("saved as %s", path)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, %v", info.Mode(), err)
	}

	if err = r.in.Close(); err != nil {
		t.Fatal(err)
	}

	r.event("left")

	if err = next(t, r.done, "the end"); err != nil {
		t.Fatal(err)
	}

	if _, err = os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the file outlived the session: %v", err)
	}
}

// Arena describes a file that is too large instead of sending it.
func TestAttachmentWithoutItsContentIsRefused(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{"/agent-api/attachment/view": {
		http.StatusOK,
		`{"filename":"film.mov","mimeType":"video/quicktime","sizeBytes":20000000,"note":"file too large"}`,
	}})
	r.online()
	r.command(line{"id": "1", "op": "attachment", "args": line{"id": "a1"}})

	if got := r.event("result"); got["ok"] != nil || got["code"] != "TOO_LARGE" {
		t.Fatalf("answered %v", got)
	}
}
