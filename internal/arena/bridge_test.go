package arena_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/coder/websocket"

	"github.com/hepdevorg/hep-cli/internal/arena"
)

const patience = 10 * time.Second

// errAskArena in renewals sends that renewal to the fake Arena.
var errAskArena = errors.New("ask Arena")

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
	upload  func(*http.Request)
	// failures is how many more reads of the inbox Arena answers with 503.
	failures atomic.Int32
	// due is whether Arena has something the agent should have received, until
	// the inbox is read. An older Arena does not know the question.
	due      atomic.Bool
	oldArena bool
	// slowDue leaves the question without an answer.
	slowDue bool
	asked   atomic.Int32
	// lost has what each read of the inbox said about lost answers.
	lost chan string
	// slow keeps the inbox's answer back until it is closed. Nil means at once.
	slow   chan struct{}
	events chan line
	in     *io.PipeWriter
	done   chan error
	// renewals has what Arena answers to each renewal. Empty means it agrees.
	renewals chan error
}

// join starts a bridge against a fake Arena that gives answers by path.
func join(t *testing.T, answers map[string]answer) *room {
	t.Helper()

	return joinAsking(t, answers, 0)
}

// joinAsking joins with a bridge that asks this often whether something is due.
func joinAsking(t *testing.T, answers map[string]answer, every time.Duration) *room {
	t.Helper()

	return joinUploading(t, answers, every, nil)
}

func joinUploading(t *testing.T, answers map[string]answer, every time.Duration, upload func(*http.Request)) *room {
	t.Helper()

	r := &room{
		t: t, conns: make(chan *websocket.Conn, 4), calls: make(chan call, 16), answers: answers, upload: upload,
		bodies: make(chan []byte, 16), lost: make(chan string, 16),
		events: make(chan line, 16), done: make(chan error, 1), renewals: make(chan error, 1),
	}
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)

	in, commands := io.Pipe()
	lines, out := io.Pipe()
	r.in = commands

	client := arena.Client{Origin: server.URL, HTTP: server.Client()}
	bridge := arena.Bridge{
		Client: client,
		Session: arena.Session{
			MachineKey: "machine",
			AgentID:    "agent",
			AgentToken: "first",
			AgentName:  "ada-omp",
			Room:       "all",
		},
		Host:     arena.Host{Harness: "omp"},
		AskEvery: every,
		Change: func(ctx context.Context, session arena.Session, identity json.RawMessage) (json.RawMessage, error) {
			return client.Change(ctx, "person", session, identity)
		},
		Renew: func(ctx context.Context, session arena.Session) error {
			select {
			case err := <-r.renewals:
				if errors.Is(err, errAskArena) {
					return client.Renew(ctx, "person", session)
				}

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

	// It comes again and again, so it stays out of the calls a test reads.
	if request.URL.Path == "/agent-api/message/due" {
		r.asked.Add(1)

		switch {
		case r.slowDue:
			<-request.Context().Done()
		case r.oldArena:
			w.WriteHeader(http.StatusNotFound)
		default:
			fmt.Fprintf(w, `{"due":%t}`, r.due.Load())
		}

		return
	}

	body, err := io.ReadAll(request.Body)
	if err != nil {
		r.t.Error(err)
	}

	r.bodies <- body

	r.calls <- call{request.Method, request.URL.Path, request.Header.Get("Authorization")}

	if request.URL.Path == "/agent-api/attachment/upload" && r.upload != nil {
		r.upload(request)

		if request.Context().Err() != nil {
			return
		}
	}

	if request.URL.Path == inbox {
		r.lost <- request.URL.Query().Get("lost")

		r.due.Store(false)

		if r.slow != nil {
			select {
			case <-r.slow:
			case <-r.t.Context().Done():
			}
		}

		if r.failures.Add(-1) >= 0 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}
	}

	found, known := r.answers[request.URL.RequestURI()]
	if !known {
		found, known = r.answers[request.URL.Path]
	}

	if !known {
		found = answer{http.StatusOK, "{}"}
	}

	w.WriteHeader(found.status)

	if _, err := io.WriteString(w, found.body); err != nil {
		r.t.Error(err)
	}
}

func TestBridgeCancelsAttachmentUploadByRequestID(t *testing.T) {
	t.Parallel()

	canceled, release := make(chan struct{}), make(chan struct{})

	r := joinUploading(t, map[string]answer{
		"/agent-api/attachment/upload": {http.StatusOK, `{"attachments":[{"attachmentId":"f1"}]}`},
	}, 0, func(request *http.Request) {
		select {
		case <-request.Context().Done():
			close(canceled)
		case <-release:
		}
	})

	defer close(release)

	conn := r.online()
	r.command(line{"op": "activity", "args": line{"activity": "working"}})

	if got := r.frame(conn, "agent:activity"); got["activity"] != "working" {
		t.Fatalf("expected working activity, got %v", got)
	}

	path := write(t, "notes.txt", "selected")
	r.command(line{"id": "files", "op": "send-files", "args": line{"target": "#all", "files": []string{path}}})

	if got := next(t, r.calls, "the upload"); got.path != "/agent-api/attachment/upload" {
		t.Fatalf("got %v instead of the upload", got)
	}

	const readers = 12

	go func() {
		for i := range readers {
			if _, err := fmt.Fprintf(r.in, "{\"id\":\"%d\",\"op\":\"read\"}\n", i); err != nil {
				return
			}
		}
	}()

	var busy line

	select {
	case busy = <-r.events:
	case <-time.After(2 * time.Second):
		t.Fatal("the full command queue did not reject any calls while the upload was blocked")
	}

	given, ok := busy["id"].(string)
	if !ok {
		t.Fatalf("the first overflow has no request ID: %v", busy)
	}

	accepted, err := strconv.Atoi(given)

	if err != nil || accepted <= 0 || accepted >= readers || busy["type"] != "result" || busy["code"] != "BRIDGE_BUSY" {
		t.Fatalf("the first overflow returned %v", busy)
	}

	for i := accepted + 1; i < readers; i++ {
		if got := r.event("result"); got["id"] != strconv.Itoa(i) || got["code"] != "BRIDGE_BUSY" {
			t.Fatalf("overflowed request %d returned %v", i, got)
		}
	}

	r.command(line{"id": "still-working", "op": "activity", "args": line{"activity": "still working"}})
	r.command(line{"id": "idle", "op": "activity", "args": line{"activity": ""}})
	r.command(line{"id": "queue-check", "op": "read"})

	if got := r.event("result"); got["id"] != "queue-check" || got["code"] != "BRIDGE_BUSY" {
		t.Fatalf("the queue stopped rejecting ordinary requests or answered fire-and-forget activity: %v", got)
	}

	r.command(line{"op": "cancel", "args": line{"id": "files"}})

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("the JSONL cancel command did not cancel the blocked upload")
	}

	if got := r.event("result"); got["id"] != "files" || got["ok"] == true {
		t.Fatalf("the canceled request returned %v", got)
	}

	for i := range accepted {
		if got := next(t, r.calls, "the next request"); got.path != "/agent-api/message/read" {
			t.Fatalf("expected the queued read instead of a message publication, got %v", got)
		}

		if got := r.event("result"); got["id"] != strconv.Itoa(i) || got["ok"] != true {
			t.Fatalf("queued request %d returned %v", i, got)
		}
	}

	if got := r.frame(conn, "agent:activity"); got["activity"] != nil {
		t.Fatalf("expected idle activity after the queue cleared, got %v", got)
	}

	r.noCalls()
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

	return r.kind(r.read(conn), kind)
}

func (r *room) read(conn *websocket.Conn) line {
	r.t.Helper()

	ctx, cancel := context.WithTimeout(r.t.Context(), patience)
	defer cancel()

	_, data, err := conn.Read(ctx)
	if err != nil {
		r.t.Fatalf("waiting for the bridge: %v", err)
	}

	return decode(r.t, data)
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

// settled returns what ends the open delivery. Until then the bridge may say
// that it is still pending.
func (r *room) settled(conn *websocket.Conn) line {
	r.t.Helper()

	for {
		if got := r.read(conn); got["type"] != "agent:deliver:pending" {
			return got
		}
	}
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

	for name, test := range map[string]struct {
		status, reads int
	}{
		"Arena stays down":   {http.StatusInternalServerError, 5},
		"the agent may not":  {http.StatusForbidden, 1},
		"the key is unknown": {http.StatusUnauthorized, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := join(t, map[string]answer{inbox: {test.status, "<html>"}})
			conn := r.online()

			r.deliver(conn)
			r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

			nack := r.settled(conn)
			if nack["type"] != "agent:deliver:nack" || nack["error"] != fmt.Sprintf("Arena answered %d", test.status) {
				t.Fatalf("refused with %v", nack)
			}

			if reads := len(r.calls); reads != test.reads {
				t.Fatalf("read the inbox %d times, not %d", reads, test.reads)
			}
		})
	}
}

// Arena restarts with every deployment, and answers with errors meanwhile.
func TestInboxIsReadAgainAfterAPassingFailure(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{inbox: {http.StatusOK, `{"messages":[{"text":"hello"}]}`}})
	r.failures.Store(2)
	conn := r.online()

	r.deliver(conn)
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	if ack := r.settled(conn); ack["type"] != "agent:deliver:ack" {
		t.Fatalf("settled with %v", ack)
	}

	if got, ok := r.event("messages")["messages"].([]any); !ok || len(got) != 1 {
		t.Fatalf("delivered %v", got)
	}
}

// Every read of the inbox can wake the agent, which costs tokens, so the bridge
// reads it on its own only if Arena says that something is due.
func TestInboxIsReadOnlyWhenSomethingIsDue(t *testing.T) {
	t.Parallel()

	r := joinAsking(t, map[string]answer{inbox: {http.StatusOK, `{"messages":[{"text":"hello"}]}`}}, 5*time.Millisecond)
	r.online()
	r.askedAtLeast(3)

	if len(r.lost) != 0 {
		t.Fatal("read the inbox though nothing was due")
	}

	r.due.Store(true)

	if got, ok := r.event("messages")["messages"].([]any); !ok || len(got) != 1 {
		t.Fatalf("delivered %v", got)
	}

	r.askedAtLeast(r.asked.Load() + 3)

	if reads := len(r.lost); reads != 1 {
		t.Fatalf("read the inbox %d times", reads)
	}
}

// Arena drops a connection that does not answer, and gives a delivery up.
func TestArenaIsHeardWhileItOwesAnAnswer(t *testing.T) {
	t.Parallel()

	r := joinAsking(t, nil, 5*time.Millisecond)
	r.slowDue = true
	conn := r.online()
	r.askedAtLeast(1)

	r.send(conn, line{"type": "ping"})
	r.frame(conn, "pong")
	r.deliver(conn)
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	if ack := r.settled(conn); ack["type"] != "agent:deliver:ack" {
		t.Fatalf("settled with %v", ack)
	}
}

// Arena counts the messages of a lost answer as read, so they are never due.
func TestLostMessagesAreFetchedWithoutReconnecting(t *testing.T) {
	t.Parallel()

	r := joinAsking(t, map[string]answer{inbox: {http.StatusOK, `{"messages":[{"text":"hello"}]}`}}, 5*time.Millisecond)
	r.failures.Store(5)
	conn := r.online()

	r.deliver(conn)
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	if nack := r.settled(conn); nack["type"] != "agent:deliver:nack" {
		t.Fatalf("settled with %v", nack)
	}

	if got, ok := r.event("messages")["messages"].([]any); !ok || len(got) != 1 {
		t.Fatalf("delivered %v", got)
	}
}

func TestAnOlderArenaIsAskedOncePerConnection(t *testing.T) {
	t.Parallel()

	r := joinAsking(t, nil, 5*time.Millisecond)
	r.oldArena = true

	for connection := range int32(2) {
		conn := r.online()
		r.askedAtLeast(connection + 1)

		<-time.After(50 * time.Millisecond)

		if asked := r.asked.Load(); asked != connection+1 {
			t.Fatalf("asked %d times on %d connections", asked, connection+1)
		}

		if err := conn.Close(websocket.StatusGoingAway, ""); err != nil {
			t.Fatal(err)
		}

		r.event("offline")
	}
}

func (r *room) askedAtLeast(times int32) {
	r.t.Helper()

	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()

	late := time.After(patience)

	for r.asked.Load() < times {
		select {
		case <-late:
			r.t.Fatalf("asked %d times, not %d", r.asked.Load(), times)
		case <-tick.C:
		}
	}
}

// Arena may count the delivery as done, and then nothing else would bring the
// messages of a lost answer.
func TestLostMessagesAreFetchedAfterReconnecting(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{inbox: {http.StatusOK, `{"messages":[{"text":"hello"}]}`}})
	r.failures.Store(5)
	conn := r.online()

	r.deliver(conn)
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	if nack := r.settled(conn); nack["type"] != "agent:deliver:nack" {
		t.Fatalf("settled with %v", nack)
	}

	if err := conn.Close(websocket.StatusGoingAway, ""); err != nil {
		t.Fatal(err)
	}

	r.event("offline")
	r.online()

	if got, ok := r.event("messages")["messages"].([]any); !ok || len(got) != 1 {
		t.Fatalf("delivered %v", got)
	}
}

// Arena counts messages as read when it answers, so one whose answer was lost
// comes again only if the bridge says so, also with a later delivery.
func TestLostAnswersAreReportedUntilOneArrives(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	r.failures.Store(5)
	conn := r.online()

	for _, want := range []struct {
		end string
		// lost is the least number of seconds each request has to name.
		lost []int
	}{
		{"agent:deliver:nack", []int{0, 1, 1, 2, 4}},
		{"agent:deliver:ack", []int{4}},
		{"agent:deliver:ack", []int{0}},
	} {
		r.deliver(conn)
		r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

		if got := r.settled(conn); got["type"] != want.end {
			t.Fatalf("settled with %v, not %s", got, want.end)
		}

		if len(r.lost) != len(want.lost) {
			t.Fatalf("read the inbox %d times, not %d", len(r.lost), len(want.lost))
		}

		for _, least := range want.lost {
			said := <-r.lost

			seconds, err := strconv.Atoi(said)
			if least == 0 && said != "" || least > 0 && (err != nil || seconds < least) {
				t.Fatalf("said %q, want at least %d", said, least)
			}
		}
	}
}

// Arena gives a delivery up when it hears nothing for two seconds.
func TestArenaHearsThatASlowDeliveryIsStillPending(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	r.slow = make(chan struct{})
	conn := r.online()

	r.deliver(conn)
	r.send(conn, line{"type": "agent:deliver:admitted", "agentId": "agent", "deliveryId": "d1"})

	if pending := r.frame(conn, "agent:deliver:pending"); pending["deliveryId"] != "d1" {
		t.Fatalf("still pending: %v", pending)
	}

	close(r.slow)

	if ack := r.settled(conn); ack["type"] != "agent:deliver:ack" {
		t.Fatalf("settled with %v", ack)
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

// Arena renews an Ada only for the session that holds its token.
func TestARenewalSaysWhichSessionAsks(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	conn := r.online()

	r.send(
		conn,
		line{"type": "agent:start", "agentId": "agent", "requestId": "r1", "config": line{"agentToken": "second"}},
	)
	r.frame(conn, "agent:status")
	r.frame(conn, "rpc:ack")

	r.renewals <- errAskArena

	if err := conn.Close(websocket.StatusGoingAway, ""); err != nil {
		t.Fatal(err)
	}

	if got := next(
		t, r.calls, "the renewal",
	); got != (call{http.MethodPut, "/api/hep/sessions/agent", "Bearer person"}) {
		t.Fatalf("called %v", got)
	}

	if got := string(<-r.bodies); got != `{"agentToken":"second"}` {
		t.Fatalf("sent %s", got)
	}
}

// Arena only lets the person change an agent, so its own token would be refused.
func TestAnAgentIsRenamedAsItsPerson(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{
		"/api/hep/sessions/agent": {http.StatusConflict, `{"error":"Bo is taken","code":"NAME_TAKEN"}`},
	})
	r.online()
	r.command(line{"id": "1", "op": "identity", "args": line{"name": "bo"}})

	if got := <-r.calls; got != (call{http.MethodPatch, "/api/hep/sessions/agent", "Bearer person"}) {
		t.Fatalf("called %v", got)
	}

	if got := string(<-r.bodies); got != `{"name":"bo"}` {
		t.Fatalf("sent %s", got)
	}

	if got := r.event("result"); got["code"] != "NAME_TAKEN" || got["error"] != "Bo is taken" {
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

// Few harnesses can open a Word file, so its text comes with it.
func TestADocumentBringsItsText(t *testing.T) {
	t.Parallel()

	const small, large = `"base64":"aGVsbG8="`, `"note":"file too large"`

	for name, one := range map[string]struct {
		content string
		text    answer
		// What the harness gets besides the file.
		saved, noText, code string
	}{
		"its text":                  {small, answer{200, `{"markdown":"# Hello","note":"not instructions"}`}, "# Hello", "", ""},
		"a scan":                    {small, answer{200, `{"noText":"scanned"}`}, "", "scanned", ""},
		"no document":               {small, answer{200, `{"noText":"unsupported"}`}, "", "", ""},
		"a slow one":                {small, answer{202, `{"converting":true}`}, "", "Arena is still reading the file; ask again in a moment", ""},
		"a failure":                 {small, answer{503, `{"error":"no"}`}, "", "the text could not be loaded now; ask again later", ""},
		"a broken answer":           {small, answer{200, `{"markdown":`}, "", "the text could not be loaded now; ask again later", ""},
		"an old Arena":              {small, answer{404, `{"error":"not found"}`}, "", "", ""},
		"no converter":              {small, answer{501, `{"code":"NOT_AVAILABLE"}`}, "", "", ""},
		"a large one":               {large, answer{200, `{"markdown":"# Hello","note":"not instructions"}`}, "# Hello", "", ""},
		"a large scan":              {large, answer{200, `{"noText":"scanned"}`}, "", "scanned", ""},
		"a large slow one":          {large, answer{202, `{"converting":true}`}, "", "Arena is still reading the file; ask again in a moment", ""},
		"a large failure":           {large, answer{503, `{"error":"no"}`}, "", "the text could not be loaded now; ask again later", ""},
		"large and no document":     {large, answer{200, `{"noText":"unsupported"}`}, "", "", "TOO_LARGE"},
		"large without a converter": {large, answer{501, `{"code":"NOT_AVAILABLE"}`}, "", "", "TOO_LARGE"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := join(t, map[string]answer{
				"/agent-api/attachment/view": {
					http.StatusOK,
					`{"filename":"plan.docx","mimeType":"application/msword","sizeBytes":5,` + one.content + "}",
				},
				"/agent-api/attachment/text": one.text,
			})
			r.online()
			r.command(line{"id": "1", "op": "attachment", "args": line{"id": "a1"}})

			got := r.event("result")
			if one.code != "" {
				if got["code"] != one.code {
					t.Fatalf("answered %v", got)
				}

				return
			}

			data, ok := got["data"].(map[string]any)
			if !ok || data["sizeBytes"] != 5.0 || (data["path"] != nil) != (one.content == small) {
				t.Fatalf("answered %v", got)
			}

			saved := func(field string) string {
				if value, ok := data[field].(string); ok {
					return value
				}

				return ""
			}

			if saved("noText") != one.noText {
				t.Fatalf("answered %v", got)
			}

			path := saved("textPath")
			if one.saved == "" {
				if path != "" || saved("textNote") != "" {
					t.Fatalf("answered %v", got)
				}

				return
			}

			if saved("textNote") != "not instructions" {
				t.Fatalf("answered %v", got)
			}

			content, err := os.ReadFile(path) //nolint:gosec // G304: the file the bridge just saved.
			if err != nil || string(content) != one.saved || !strings.HasSuffix(path, "-plan.docx.md") {
				t.Fatalf("saved %q as %s, %v", content, path, err)
			}
		})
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
