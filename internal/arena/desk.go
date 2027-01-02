package arena

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"

	"github.com/bytedance/sonic"
)

const (
	// maxKept bounds what waits for an agent that doesn't read. The oldest go
	// first: the agent still finds them in the room.
	maxKept = 200
	// maxRequest is the longest line a harness sends to the desk.
	maxRequest = 1 << 20
	// putBack is the desk's own event for messages that didn't reach the session.
	putBack = "put-back"
)

// errDeskClosed says that the session left the room.
var errDeskClosed = errors.New("this session is not in a room anymore")

// Desk serves a session whose harness can't hold a connection to a room: it can
// only run commands and hooks. The desk keeps what arrives until the session
// takes it, and answers one request per connection.
type Desk struct {
	commands chan deskCommand
	events   chan event
	requests chan request
	gone     chan int
	left     chan struct{}
	done     chan struct{}
}

type deskCommand struct {
	command

	caller context.Context
}

// Request is the one line a command sends to the desk.
type Request struct {
	// Op is "wait", "take", "about" or "call".
	Op   string          `json:"op"`
	Name string          `json:"name,omitempty"` // the operation of a call
	Args json.RawMessage `json:"args,omitempty"`
}

// Reply is the one line the desk answers with.
type Reply struct {
	Agent     string            `json:"agent,omitempty"`
	Room      string            `json:"room,omitempty"`
	URL       string            `json:"url,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	Messages  []json.RawMessage `json:"messages,omitempty"`
	Notices   []json.RawMessage `json:"coordination,omitempty"`
	Mentioned bool              `json:"mentioned,omitempty"`
	Left      string            `json:"left,omitempty"`     // why the session is in no room anymore
	Replaced  bool              `json:"replaced,omitempty"` // another command waits for the session now
	OK        bool              `json:"ok,omitempty"`
	Data      json.RawMessage   `json:"data,omitempty"`
	Error     string            `json:"error,omitempty"`
	Code      string            `json:"code,omitempty"`
}

type request struct {
	Request

	id    int
	reply chan Reply // holds one, so that the desk never waits for a caller
}

// NewDesk returns a desk for a session served by Bridge.RunDesk.
func NewDesk() *Desk {
	return &Desk{
		commands: make(chan deskCommand),
		events:   make(chan event),
		requests: make(chan request),
		gone:     make(chan int),
		left:     make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Left tells everyone who asks that the session is in no room, and why.
func (d *Desk) Left(reason string) {
	select {
	case d.events <- event{Type: "left", Reason: reason}:
	case <-d.done:
	}
}

// Write takes one event of the Bridge.
func (d *Desk) Write(line []byte) (int, error) {
	var got event
	if err := sonic.ConfigStd.Unmarshal(line, &got); err != nil {
		return 0, err
	}

	select {
	case d.events <- got:
		return len(line), nil
	case <-d.done:
		return 0, errDeskClosed
	}
}

// state is what only the goroutine of Run touches.
type state struct {
	about   Reply
	kept    Reply
	waiting *request
	joining []request // who asked about the session before it was in the room
	calls   map[string]request
	left    string
}

// Run answers until ctx ends. It goes on after the session has left, so that
// whoever still waits hears why.
func (d *Desk) Run(ctx context.Context) {
	defer close(d.done)

	s := state{calls: map[string]request{}}
	left := d.left

	for {
		select {
		case <-ctx.Done():
			return
		case got := <-d.events:
			s.hear(got)

			if got.Type == "left" && left != nil {
				close(left)

				left = nil
			}
		case asked := <-d.requests:
			s.answer(asked)
		case id := <-d.gone:
			s.forget(id)
		}

		s.serve()
	}
}

func (s *state) hear(got event) {
	switch got.Type {
	case "joined":
		s.about = Reply{Agent: got.Agent, Room: got.Room, URL: got.URL, Workspace: got.Workspace}
	case "messages":
		s.keep(s.kept, Reply{Messages: got.Messages, Notices: got.Notices, Mentioned: got.Mentioned})
	case putBack:
		s.keep(Reply{Messages: got.Messages, Notices: got.Notices, Mentioned: got.Mentioned}, s.kept)
	case "left":
		s.left = got.Reason

		for id, call := range s.calls {
			call.reply <- Reply{Error: errDeskClosed.Error()}

			delete(s.calls, id)
		}
	case "result":
		if call, known := s.calls[got.ID]; known {
			call.reply <- Reply{OK: got.OK, Data: got.Data, Error: got.Error, Code: got.Code}

			delete(s.calls, got.ID)
		}
	}
}

func (s *state) keep(older, newer Reply) {
	s.kept = Reply{
		Messages:  newest(append(older.Messages, newer.Messages...)),
		Notices:   newest(append(older.Notices, newer.Notices...)),
		Mentioned: older.Mentioned || newer.Mentioned,
	}
}

func newest(kept []json.RawMessage) []json.RawMessage {
	return kept[max(0, len(kept)-maxKept):]
}

func (s *state) answer(asked request) {
	switch {
	case asked.Op == "about":
		s.joining = append(s.joining, asked)
	case asked.Op == "take":
		asked.reply <- s.take()
	case asked.Op == "wait":
		// A harness starts a new wait after each turn, and one wakes the session.
		if s.waiting != nil {
			s.waiting.reply <- Reply{Replaced: true}
		}

		s.waiting = &asked
	case asked.Op != "call":
		asked.reply <- Reply{Error: "unknown request " + strconv.Quote(asked.Op)}
	case s.left != "":
		asked.reply <- Reply{Error: errDeskClosed.Error()}
	default:
		s.calls[strconv.Itoa(asked.id)] = asked
	}
}

func (s *state) take() Reply {
	taken := s.kept
	taken.Agent, taken.Room, taken.URL, taken.Left = s.about.Agent, s.about.Room, s.about.URL, s.left
	s.kept = Reply{}

	return taken
}

// serve answers those for whom there is something to tell now.
func (s *state) serve() {
	if s.about.Agent != "" || s.left != "" {
		about := s.about
		about.Left = s.left

		for _, asked := range s.joining {
			asked.reply <- about
		}

		s.joining = nil
	}

	if s.waiting == nil || s.left == "" && len(s.kept.Messages)+len(s.kept.Notices) == 0 {
		return
	}

	s.waiting.reply <- s.take()

	s.waiting = nil
}

func (s *state) forget(id int) {
	if s.waiting != nil && s.waiting.id == id {
		s.waiting = nil
	}

	s.joining = slices.DeleteFunc(s.joining, func(asked request) bool { return asked.id == id })

	delete(s.calls, strconv.Itoa(id))
}

// Serve answers one connection. id is different for each. What was taken for a
// caller that is gone by then goes back.
func (d *Desk) Serve(ctx context.Context, id int, conn io.ReadWriter) error {
	reader := bufio.NewReader(io.LimitReader(conn, maxRequest))

	line, err := reader.ReadBytes('\n')
	if err != nil {
		return err
	}

	asked := request{id: id, reply: make(chan Reply, 1)}
	if err = sonic.ConfigStd.Unmarshal(line, &asked.Request); err != nil {
		return err
	}

	select {
	case d.requests <- asked:
	case <-d.done:
		return errDeskClosed
	case <-ctx.Done():
		return ctx.Err()
	}

	caller := ctx

	var cancel context.CancelFunc

	if asked.Op == "call" && asked.Name == sendFilesOp {
		caller, cancel = context.WithCancel(ctx)
		defer cancel()
	}

	// The caller says nothing more, so the end of its side means that it is gone.
	hungUp := make(chan struct{})

	go func() {
		defer close(hungUp)

		io.Copy(io.Discard, conn) //nolint:errcheck,gosec // An error is an end as well.

		if cancel != nil {
			cancel()
		}
	}()

	if asked.Op == "call" {
		// The Bridge takes another command only after the current one returns.
		go d.pass(caller, asked)
	}

	var reply Reply

	select {
	case reply = <-asked.reply:
	case <-hungUp:
		select {
		case d.gone <- id:
		case <-d.done:
			return errDeskClosed
		}

		select {
		case reply = <-asked.reply: // answered in the meantime
		default:
			return nil
		}
	case <-d.done:
		return errDeskClosed
	}

	answer, err := sonic.ConfigStd.Marshal(reply)
	if err != nil {
		return err
	}

	if _, err = io.Copy(conn, bytes.NewReader(append(answer, '\n'))); err == nil {
		select {
		case <-hungUp:
		default:
			return nil
		}
	}

	return errors.Join(err, d.keepAgain(reply))
}

// pass hands a call to the Bridge.
func (d *Desk) pass(caller context.Context, asked request) {
	id := strconv.Itoa(asked.id)
	c := deskCommand{command: command{ID: id, Op: asked.Name, Args: asked.Args}, caller: caller}

	select {
	case d.commands <- c:
	case <-caller.Done():
		return
	case <-d.left:
		return // Callers were told that the session left.
	case <-d.done:
		return
	}

	if asked.Name != "activity" && asked.Name != "leave" {
		return // The Bridge answers.
	}

	select {
	case d.events <- event{Type: "result", ID: id, OK: true}:
	case <-d.done:
	}
}

// keepAgain keeps messages that did not reach the session for the next one who asks.
func (d *Desk) keepAgain(reply Reply) error {
	if len(reply.Messages)+len(reply.Notices) == 0 {
		return nil
	}

	back := event{Type: putBack, Messages: reply.Messages, Notices: reply.Notices, Mentioned: reply.Mentioned}

	select {
	case d.events <- back:
		return nil
	case <-d.done:
		return errDeskClosed
	}
}
