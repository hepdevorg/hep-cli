package arena

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bytedance/sonic"
)

// desk is a running desk, with this test in the place of the Bridge.
type desk struct {
	*Desk

	t        *testing.T
	commands <-chan deskCommand
	next     atomic.Int64
}

func openDesk(t *testing.T) *desk {
	t.Helper()

	server := NewDesk()
	d := &desk{Desk: server, t: t, commands: server.commands}

	go d.Run(t.Context())

	d.tell(event{Type: "joined", Workspace: "w1", Agent: "ada-claude", Room: "all"})

	return d
}

func (d *desk) tell(e event) {
	d.t.Helper()

	line, err := sonic.ConfigStd.Marshal(e)
	if err != nil {
		d.t.Fatal(err)
	}

	if _, err = d.Write(line); err != nil {
		d.t.Fatal(err)
	}
}

func (d *desk) message(text string) {
	d.t.Helper()
	d.tell(event{Type: "messages", Messages: []json.RawMessage{json.RawMessage(strconv.Quote(text))}})
}

// ask sends one request and returns the caller's end and what it hears.
func (d *desk) ask(asked Request) (net.Conn, <-chan Reply) {
	d.t.Helper()

	mine, theirs := net.Pipe()

	go func() {
		defer theirs.Close() //nolint:errcheck // A pipe has nothing to lose.

		//nolint:errcheck,gosec // What the caller hears is what counts.
		d.Serve(d.t.Context(), int(d.next.Add(1)), theirs)
	}()

	line, err := sonic.ConfigStd.Marshal(asked)
	if err != nil {
		d.t.Fatal(err)
	}

	if _, err = mine.Write(append(line, '\n')); err != nil {
		d.t.Fatal(err)
	}

	heard := make(chan Reply, 1)

	go func() {
		defer close(heard)

		var reply Reply
		if line, err := bufio.NewReader(mine).
			ReadBytes('\n'); err == nil &&
			sonic.ConfigStd.Unmarshal(line, &reply) == nil {
			heard <- reply
		}
	}()

	return mine, heard
}

func (d *desk) hear(heard <-chan Reply) Reply {
	d.t.Helper()

	select {
	case reply, answered := <-heard:
		if !answered {
			d.t.Fatal("the desk hung up")
		}

		return reply
	case <-time.After(5 * time.Second):
		d.t.Fatal("no answer")

		return Reply{}
	}
}

func texts(reply Reply) string {
	all := make([]string, 0, len(reply.Messages))
	for _, message := range reply.Messages {
		all = append(all, string(message))
	}

	return strings.Join(all, " ")
}

// A session that works listens to nothing. What arrives meanwhile comes with the next wait.
func TestDeskKeepsMessagesWhileNobodyWaits(t *testing.T) {
	d := openDesk(t)
	d.message("one")
	d.message("two")

	_, heard := d.ask(Request{Op: "wait"})
	if got := d.hear(heard); texts(got) != `"one" "two"` || got.Agent != "ada-claude" {
		t.Fatalf("got %+v", got)
	}

	_, heard = d.ask(Request{Op: "take"})
	if got := d.hear(heard); len(got.Messages) != 0 {
		t.Fatalf("told twice: %+v", got)
	}
}

func TestDeskWakesOnlyTheNewestWait(t *testing.T) {
	first, second := make(chan Reply, 1), make(chan Reply, 1)

	var s state

	s.answer(request{Request: Request{Op: "wait"}, id: 1, reply: first})
	s.answer(request{Request: Request{Op: "wait"}, id: 2, reply: second})

	if got := <-first; !got.Replaced {
		t.Fatalf("the old wait goes on: %+v", got)
	}

	s.forget(1) // Its caller hangs up now, which must not end the new wait.
	s.hear(event{Type: "messages", Messages: []json.RawMessage{json.RawMessage(`"hello"`)}})
	s.serve()

	select {
	case got := <-second:
		if texts(got) != `"hello"` {
			t.Fatalf("got %+v", got)
		}
	default:
		t.Fatal("the new wait was not told")
	}
}

// A hook that its harness has killed must not take a message with it. The desk
// may notice only when it hands the message over. Then it comes with the next wait.
func TestDeskKeepsTheMessagesOfACallerThatIsGone(t *testing.T) {
	d := openDesk(t)

	conn, heard := d.ask(Request{Op: "wait"})
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	<-heard

	d.message("one")
	d.message("two")

	got := map[string]int{}

	for len(got) < 2 {
		_, heard = d.ask(Request{Op: "wait"})
		for _, message := range d.hear(heard).Messages {
			got[string(message)]++
		}
	}

	if got[`"one"`] != 1 || got[`"two"`] != 1 {
		t.Fatalf("got %v", got)
	}
}

// Regression: a second call while the first one is under way stopped the desk for good.
func TestDeskAnswersWhileACallTakesLong(t *testing.T) {
	d := openDesk(t)

	_, slow := d.ask(Request{Op: "call", Name: "read", Args: json.RawMessage(`{"target":"#all"}`)})

	first := <-d.commands
	if first.Op != "read" {
		t.Fatalf("command %+v", first)
	}

	_, waiting := d.ask(Request{Op: "call", Name: "send"})
	_, about := d.ask(Request{Op: "about"})

	if got := d.hear(about); got.Workspace != "w1" {
		t.Fatalf("a session couldn't return without its room's workspace: %+v", got)
	}

	d.message("meanwhile")
	d.tell(event{Type: "result", ID: first.ID, OK: true, Data: json.RawMessage(`{"n":1}`)})

	if got := d.hear(slow); !got.OK || string(got.Data) != `{"n":1}` {
		t.Fatalf("got %+v", got)
	}

	second := <-d.commands
	if second.Op != "send" {
		t.Fatalf("command %+v", second)
	}

	d.tell(event{Type: "result", ID: second.ID, Error: "no such room", Code: "NOT_FOUND"})

	if got := d.hear(waiting); got.OK || got.Code != "NOT_FOUND" {
		t.Fatalf("got %+v", got)
	}
}

func TestDeskDoesNotStartQueuedUploadAfterSessionEnds(t *testing.T) {
	args := attachmentArgs(t, 1)

	synctest.Test(t, func(t *testing.T) {
		type sessionKey struct{}

		ctx, stop := context.WithCancel(context.WithValue(t.Context(), sessionKey{}, "session"))
		defer stop()

		calls := make(chan *http.Request, 2)
		transport := attachmentTransport(func(r *http.Request) (*http.Response, error) {
			calls <- r

			<-r.Context().Done()

			return nil, r.Context().Err()
		})

		d := openDesk(t)
		bridge := &Bridge{
			Client: Client{Origin: "https://arena.example", HTTP: &http.Client{Transport: transport}},
			out:    d,
		}
		token := "agent-token"
		bridge.token.Store(&token)

		done := make(chan struct{})

		go func() {
			defer close(done)

			bridge.serveDeskCommands(ctx, d.Desk)
		}()

		request := Request{Op: "call", Name: sendFilesOp, Args: args}

		first, _ := d.ask(request)
		defer first.Close() //nolint:errcheck // Closing the pipe ends the call.

		started := <-calls

		second, _ := d.ask(request)
		defer second.Close() //nolint:errcheck // Closing the pipe ends the call.

		synctest.Wait() // The second caller is now waiting behind the blocked upload.
		stop()
		<-done

		if started.URL.Path != "/agent-api/attachment/upload" || started.Context().Value(sessionKey{}) != "session" {
			t.Errorf("the active upload did not start in the session context: %s", started.URL.Path)
		}

		select {
		case r := <-calls:
			t.Errorf("a queued upload made a request after the session ended: %s", r.URL.Path)
		default:
		}
	})
}

func TestDeskTellsEveryoneThatTheSessionLeft(t *testing.T) {
	d := openDesk(t)

	_, waiting := d.ask(Request{Op: "wait"})
	_, about := d.ask(Request{Op: "about"})
	d.hear(about)
	d.tell(event{Type: "left", Reason: "someone stopped this agent in Arena"})

	if got := d.hear(waiting); got.Left != "someone stopped this agent in Arena" {
		t.Fatalf("got %+v", got)
	}

	_, call := d.ask(Request{Op: "call", Name: "send"})
	if got := d.hear(call); got.Error == "" {
		t.Fatalf("a call after leaving: %+v", got)
	}
}
