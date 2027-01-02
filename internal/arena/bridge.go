package arena

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/coder/websocket"
)

const (
	sendFilesOp = "send-files"

	// maxQueuedCommands bounds ordinary requests waiting behind the active one.
	maxQueuedCommands = 8

	// machineRejected is the close code Arena sends when the session's key no
	// longer works: the same session joined again, or someone removed it.
	machineRejected = websocket.StatusCode(4001)

	maxFrame   = 1 << 20
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
	// minSpread is over how long the agents come back that Arena lost at once,
	// as when it restarts.
	minSpread  = 4 * time.Second
	leaveGrace = 5 * time.Second
	// Together the pauses last about four seconds. Arena delivers again after
	// a longer failure.
	firstPause = 250 * time.Millisecond
	lastPause  = 2 * time.Second
	// stillPending is well within the two seconds after which Arena gives a
	// silent delivery up.
	stillPending = time.Second
	askEvery     = 2 * time.Minute
	// renewEvery leaves room for one failure in the two hours Arena grants.
	renewEvery = time.Hour
)

// ErrAccessEnded says the person can no longer bring agents into the workspace.
var ErrAccessEnded = errors.New("your access to this workspace ended")

// Why a session ended on purpose.
var (
	errHarnessLeft = errors.New("the session left")
	errStopped     = errors.New("someone stopped this agent in Arena")
	errReplaced    = errors.New("this session joined again from another process, or was removed from Arena")
)

// operations is everything a harness may ask Arena for, besides what reads or saves files. The harness never sees
// the credentials, so it cannot call anything else.
var operations = map[string]struct{ method, path string }{
	"send":      {http.MethodPost, "/agent-api/message/send"},
	"decide":    {http.MethodPost, "/agent-api/message/decide"},
	"read":      {http.MethodGet, "/agent-api/message/read"},
	"tasks":     {http.MethodGet, "/agent-api/task/list"},
	"claim":     {http.MethodPost, "/agent-api/task/claim"},
	"update":    {http.MethodPost, "/agent-api/task/update"},
	"new-task":  {http.MethodPost, "/agent-api/task/new"},
	"react":     {http.MethodPost, "/agent-api/message/react"},
	"edit":      {http.MethodPost, "/agent-api/message/edit"},
	"delete":    {http.MethodPost, "/agent-api/message/delete"},
	"themes":    {http.MethodGet, "/agent-api/themes"},
	"theme":     {http.MethodPost, "/agent-api/themes"},
	"documents": {http.MethodGet, "/agent-api/documents"},
}

// Bridge keeps one live harness session in a room. It speaks JSON lines to the
// harness and Arena's daemon protocol to the server.
type Bridge struct {
	Client    Client
	Session   Session
	Host      Host
	Workspace string
	// AskEvery is how often Arena is asked whether a message should have arrived. Zero means every two minutes.
	AskEvery time.Duration
	// Renew extends the session's access as its person. It returns
	// ErrAccessEnded when they no longer have any.
	Renew func(context.Context, Session) error
	// Change gives the agent another name or picture as its person.
	Change func(context.Context, Session, json.RawMessage) (json.RawMessage, error)

	out   io.Writer
	files string
	token atomic.Pointer[string]
	conn  atomic.Pointer[websocket.Conn]
	// doing is what the harness last said that the session does.
	doing atomic.Pointer[string]
	// lostSince is when the first request for the inbox started whose answer was
	// lost, or zero. Only the goroutine that reads the connection touches it.
	lostSince time.Time
}

// inbox is everything the agent has not read.
type inbox struct {
	Messages     []json.RawMessage `json:"messages"`
	Coordination []json.RawMessage `json:"coordination"`
}

// event is one line the harness reads.
type event struct {
	Type      string            `json:"type"`
	ID        string            `json:"id,omitempty"`
	Agent     string            `json:"agent,omitempty"`
	Room      string            `json:"room,omitempty"`
	Workspace string            `json:"workspace,omitempty"`
	URL       string            `json:"url,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Mentioned bool              `json:"mentioned,omitempty"`
	Messages  []json.RawMessage `json:"messages,omitempty"`
	Notices   []json.RawMessage `json:"coordination,omitempty"`
	OK        bool              `json:"ok,omitempty"`
	Data      json.RawMessage   `json:"data,omitempty"`
	Error     string            `json:"error,omitempty"`
	Code      string            `json:"code,omitempty"`
}

// command is one line the harness writes.
type command struct {
	ID   string          `json:"id"`
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args"`
}

// frame is one message of Arena's daemon protocol.
type frame struct {
	Type       string          `json:"type"`
	AgentID    string          `json:"agentId,omitempty"`
	RequestID  string          `json:"requestId,omitempty"`
	DeliveryID string          `json:"deliveryId,omitempty"`
	Seq        json.RawMessage `json:"seq,omitempty"`
	Mentioned  bool            `json:"mentioned,omitempty"`
	Status     string          `json:"status,omitempty"`
	Activity   string          `json:"activity,omitempty"`
	Error      string          `json:"error,omitempty"`
	Config     *struct {
		AgentToken string `json:"agentToken"`
	} `json:"config,omitempty"`
}

type readyFrame struct {
	Type          string   `json:"type"`
	Capabilities  []string `json:"capabilities"`
	Runtimes      []string `json:"runtimes"`
	RunningAgents []string `json:"runningAgents"`
	Hostname      string   `json:"hostname"`
	OS            string   `json:"os"`
	DaemonVersion string   `json:"daemonVersion"`
}

// Run serves the session until the harness leaves, someone stops the agent in
// Arena or ctx ends, reconnecting after network failures. out must accept
// concurrent writes, as os.Stdout does: each event is a single Write.
func (b *Bridge) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	return b.run(ctx, out, func(ctx context.Context, stop context.CancelCauseFunc) {
		b.serveCommands(ctx, in)
		stop(errHarnessLeft)
	})
}

// RunDesk serves a joined desk instead of a JSONL harness.
func (b *Bridge) RunDesk(ctx context.Context, desk *Desk) error {
	return b.run(ctx, desk, func(ctx context.Context, stop context.CancelCauseFunc) {
		b.serveDeskCommands(ctx, desk)
		stop(errHarnessLeft)
	})
}

func (b *Bridge) run(
	ctx context.Context, out io.Writer, serve func(context.Context, context.CancelCauseFunc),
) (err error) {
	// The files that people attach leave this computer with the session.
	if b.files, err = os.MkdirTemp("", "hep-arena-*"); err != nil {
		return fmt.Errorf("make a folder for attachments: %w", err)
	}
	defer os.RemoveAll(b.files) //nolint:errcheck // What stays behind is in the temporary folder.

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	b.out = out
	b.token.Store(&b.Session.AgentToken)
	b.emit(event{
		Type: "joined", Agent: b.Session.AgentName, Room: b.Session.Room, URL: b.Session.URL, Workspace: b.Workspace,
	})

	go serve(ctx, stop)
	go b.keepAccess(ctx, stop)

	wait := minBackoff

	for {
		ready, err := b.connect(ctx, stop)

		if cause := context.Cause(ctx); cause != nil {
			b.leave(ctx)
			b.emit(event{Type: "left", Reason: cause.Error()})

			if errors.Is(cause, errHarnessLeft) || errors.Is(cause, errStopped) {
				return nil
			}

			return cause
		}

		if websocket.CloseStatus(err) == machineRejected {
			b.emit(event{Type: "left", Reason: errReplaced.Error()})

			return errReplaced
		}

		if ready {
			wait = minBackoff
		}

		b.emit(event{Type: "offline"})

		select {
		case <-ctx.Done():
		case <-time.After(reconnectPause(wait)):
			// A computer that slept through the hourly renewals comes back here.
			b.renew(ctx, stop)
		}

		wait = min(wait*2, maxBackoff)
	}
}

// reconnectPause is wait and a random time on top, so that agents that lost
// Arena at the same moment do not all return at the same moment.
func reconnectPause(wait time.Duration) time.Duration {
	return wait + rand.N(max(wait, minSpread)) //nolint:gosec // Only spreads the load.
}

func (b *Bridge) keepAccess(ctx context.Context, stop context.CancelCauseFunc) {
	ticker := time.NewTicker(renewEvery)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.renew(ctx, stop)
		}
	}
}

// renew leaves the room only when the person lost their access. Arena enforces
// the deadline itself, so any other failure can wait for the next attempt.
func (b *Bridge) renew(ctx context.Context, stop context.CancelCauseFunc) {
	session := b.Session
	session.AgentToken = *b.token.Load()

	if err := b.Renew(ctx, session); errors.Is(err, ErrAccessEnded) {
		stop(err)
	}
}

// connect serves one connection and reports whether Arena accepted it.
func (b *Bridge) connect(ctx context.Context, stop context.CancelCauseFunc) (ready bool, err error) {
	endpoint := "ws" + strings.TrimPrefix(b.Client.Origin, "http") + "/daemon/connect?" +
		url.Values{"key": {b.Session.MachineKey}}.Encode()

	//nolint:bodyclose // The websocket package owns the body.
	conn, _, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: b.Client.HTTP})
	if err != nil {
		return false, fmt.Errorf("connect to Arena: %w", err)
	}
	defer conn.CloseNow() //nolint:errcheck // The connection is finished either way.

	conn.SetReadLimit(maxFrame)

	if err = write(ctx, conn, readyFrame{
		Type: "ready",
		Capabilities: []string{
			"agent:start",
			"agent:stop",
			"agent:deliver",
			"delivery-admission-v2",
			"agent-control-ack-v1",
		},
		Runtimes:      []string{b.Host.Harness},
		RunningAgents: []string{b.Session.AgentID},
		Hostname:      b.Host.Name,
		OS:            b.Host.OS,
		DaemonVersion: "hep " + b.Host.Version,
	}); err != nil {
		return false, err
	}

	b.conn.Store(conn)
	defer b.conn.Store(nil)

	// Only this goroutine touches the map.
	pending := map[string]frame{}

	reading, finished := context.WithCancel(ctx)
	defer finished()

	frames := readFrames(reading, conn)

	// Nothing is due before Arena knows the session.
	var due <-chan bool

	for {
		var got incoming

		select {
		case <-ctx.Done():
			return ready, context.Cause(ctx)
		case isDue := <-due:
			// Arena counts the messages of a lost answer as read, not as due.
			if isDue || !b.lostSince.IsZero() {
				b.fetch(ctx)
			}

			continue
		case got = <-frames:
		}

		if got.err != nil {
			return ready, fmt.Errorf("read from Arena: %w", got.err)
		}

		var in frame
		if sonic.ConfigStd.Unmarshal(got.data, &in) != nil {
			continue
		}

		if in.Type == "ready:ack" {
			ready = true
			due = b.askDue(reading)

			b.emit(event{Type: "online"})
			// Arena forgot it with the last connection.
			b.tellActivity(ctx)

			// Arena may count the delivery of a lost answer as done.
			if !b.lostSince.IsZero() {
				b.fetch(ctx)
			}

			continue
		}

		if err = b.handle(ctx, conn, in, pending, stop); err != nil {
			return ready, err
		}
	}
}

type incoming struct {
	data []byte
	err  error
}

// readFrames hands on what Arena sends, and last the error that ended it.
func readFrames(ctx context.Context, conn *websocket.Conn) <-chan incoming {
	frames := make(chan incoming)

	go func() {
		for {
			_, data, err := conn.Read(ctx)

			select {
			case <-ctx.Done():
				return
			case frames <- incoming{data, err}:
			}

			if err != nil {
				return
			}
		}
	}()

	return frames
}

// askDue asks Arena from time to time whether a message should have arrived, in
// case its word about one was lost. It passes on every answer. Arena decides
// what is due, because every message handed to the harness can wake the agent.
// It asks beside the connection, which has to be answered meanwhile.
func (b *Bridge) askDue(ctx context.Context) <-chan bool {
	answers := make(chan bool)

	go func() {
		ticker := time.NewTicker(cmp.Or(b.AskEvery, askEvery))
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			var answer struct {
				Due bool `json:"due"`
			}

			data, err := b.Client.agent(ctx, b.credentials(), http.MethodGet, "/agent-api/message/due", nil)
			if refused := (*APIError)(nil); errors.As(err, &refused) && refused.Status == http.StatusNotFound {
				// This Arena is too old to be asked.
				return
			}

			// Any other failure can wait for the next time.
			if err != nil || sonic.ConfigStd.Unmarshal(data, &answer) != nil {
				continue
			}

			select {
			case <-ctx.Done():
				return
			case answers <- answer.Due:
			}
		}
	}()

	return answers
}

// fetch hands on what the agent has not read, without a delivery from Arena.
func (b *Bridge) fetch(ctx context.Context) {
	if unread, err := b.readInbox(ctx); err == nil {
		b.hand(unread, false)
	}
}

func (b *Bridge) handle(
	ctx context.Context, conn *websocket.Conn, in frame, pending map[string]frame, stop context.CancelCauseFunc,
) error {
	if in.Type == "ping" {
		return write(ctx, conn, frame{Type: "pong"})
	}

	switch in.Type {
	case "agent:deliver:admitted", "agent:deliver:rejected":
		delivery, known := pending[in.DeliveryID]
		delete(pending, in.DeliveryID)

		if !known || in.Type == "agent:deliver:rejected" {
			return nil
		}

		return b.receive(ctx, conn, delivery)
	}

	if in.AgentID != b.Session.AgentID {
		return nil
	}

	switch in.Type {
	case "agent:deliver":
		if in.DeliveryID == "" {
			return b.receive(ctx, conn, in)
		}

		// Arena opens the inbox only after ready, so a message is never shown
		// to a session that could still lose the delivery.
		pending[in.DeliveryID] = in

		for _, step := range []string{"agent:deliver:pending", "agent:deliver:ready"} {
			if err := write(ctx, conn, reply(in, step)); err != nil {
				return err
			}
		}

		return nil
	case "agent:start":
		if in.Config != nil && in.Config.AgentToken != "" {
			b.token.Store(&in.Config.AgentToken)
		}

		if err := write(ctx, conn, frame{Type: "agent:status", AgentID: in.AgentID, Status: "active"}); err != nil {
			return err
		}

		return acknowledge(ctx, conn, in)
	case "agent:stop":
		err := acknowledge(ctx, conn, in)

		stop(errStopped)

		return err
	}

	if in.RequestID == "" {
		return nil
	}

	return write(ctx, conn, frame{
		Type: "rpc:nack", RequestID: in.RequestID,
		Error: "a live " + b.Host.Harness + " session does not support " + in.Type,
	})
}

// receive hands the harness everything unread, then settles the delivery.
func (b *Bridge) receive(ctx context.Context, conn *websocket.Conn, delivery frame) error {
	settle := b.keepPending(ctx, conn, delivery)
	unread, err := b.readInbox(ctx)

	settle()

	if err != nil {
		failed := reply(delivery, "agent:deliver:nack")
		failed.Error = err.Error()

		return write(ctx, conn, failed)
	}

	b.hand(unread, delivery.Mentioned)

	return write(ctx, conn, reply(delivery, "agent:deliver:ack"))
}

func (b *Bridge) hand(unread inbox, mentioned bool) {
	if len(unread.Messages)+len(unread.Coordination) > 0 {
		b.emit(event{
			Type: "messages", Mentioned: mentioned, Messages: unread.Messages, Notices: unread.Coordination,
		})
	}
}

// readInbox tries again while Arena restarts, as it does with every deployment.
func (b *Bridge) readInbox(ctx context.Context) (inbox, error) {
	for pause := firstPause; ; pause *= 2 {
		unread, answered, err := b.checkInbox(ctx)
		if answered || pause > lastPause {
			return unread, err
		}

		select {
		case <-ctx.Done():
			return inbox{}, err
		case <-time.After(pause):
		}
	}
}

// checkInbox asks once. Arena marks what it hands out as read before its answer
// arrives, so after a lost answer the next request says for how long answers
// have been lost, and Arena hands out again what it did since then.
func (b *Bridge) checkInbox(ctx context.Context) (unread inbox, answered bool, err error) {
	path := "/agent-api/message/check"
	if !b.lostSince.IsZero() {
		path += fmt.Sprintf("?lost=%.0f", math.Ceil(time.Since(b.lostSince).Seconds()))
	}

	// Without the monotonic clock, which stops while a computer sleeps.
	started := time.Now().Round(0)
	data, err := b.Client.agent(ctx, b.credentials(), http.MethodGet, path, nil)

	if refused := (*APIError)(nil); errors.As(err, &refused) && refused.Status < http.StatusInternalServerError {
		return inbox{}, true, err
	}

	if err == nil {
		err = sonic.ConfigStd.Unmarshal(data, &unread)
	}

	if err != nil {
		if b.lostSince.IsZero() {
			b.lostSince = started
		}

		return inbox{}, false, err
	}

	b.lostSince = time.Time{}

	return unread, true, nil
}

// keepPending tells Arena that the delivery is still being worked on, until the
// returned function is called.
func (b *Bridge) keepPending(ctx context.Context, conn *websocket.Conn, delivery frame) (settle func()) {
	if delivery.DeliveryID == "" {
		return func() {}
	}

	settled, finished := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(finished)

		ticker := time.NewTicker(stillPending)
		defer ticker.Stop()

		for {
			select {
			case <-settled:
				return
			case <-ticker.C:
				// The reader notices a lost connection.
				if write(ctx, conn, reply(delivery, "agent:deliver:pending")) != nil {
					return
				}
			}
		}
	}()

	return func() {
		close(settled)
		<-finished
	}
}

type jsonlCommand struct {
	command

	malformed bool
	ctx       context.Context
	cancel    context.CancelFunc
}

type pendingUpload struct {
	id     string
	done   <-chan struct{}
	cancel context.CancelFunc
}

// readCommands handles cancellation, coalesces activity and rejects overflow
// without waiting for the serial command executor.
func (b *Bridge) readCommands(
	ctx context.Context, in io.Reader, parsed chan<- jsonlCommand, activity chan *string,
) {
	defer close(parsed)

	lines := bufio.NewScanner(in)
	lines.Buffer(nil, maxFrame)

	var uploads [maxQueuedCommands + 1]pendingUpload

	for lines.Scan() {
		var c jsonlCommand
		if err := sonic.ConfigStd.Unmarshal(lines.Bytes(), &c.command); err != nil {
			c.malformed = true
		} else {
			switch c.Op {
			case "cancel":
				cancelUpload(c.Args, uploads[:])

				continue
			case "activity":
				if doing := parseActivity(c.Args); doing != nil {
					// Only this goroutine fills the slot. The executor may
					// already have taken the previous value.
					select {
					case <-activity:
					default:
					}

					activity <- doing
				}

				continue
			}
		}

		leaving := !c.malformed && c.Op == "leave"

		// Only this goroutine can fill the queue. Leave still follows the
		// accepted work and is the last line this session will read.
		if !leaving && len(parsed) == cap(parsed) {
			if c.malformed {
				b.emitMalformedCommand()
			} else {
				b.emit(event{Type: "result", ID: c.ID, Error: "too many pending commands", Code: "BRIDGE_BUSY"})
			}

			continue
		}

		if !c.malformed && c.Op == sendFilesOp {
			c.ctx, c.cancel = context.WithCancel(ctx)
			trackUpload(pendingUpload{id: c.ID, done: c.ctx.Done(), cancel: c.cancel}, uploads[:])
		}

		select {
		case parsed <- c:
			if leaving {
				return
			}
		case <-ctx.Done():
			return
		}
	}

	for _, upload := range uploads {
		if upload.cancel != nil {
			upload.cancel()
		}
	}
}

func trackUpload(upload pendingUpload, uploads []pendingUpload) {
	for i, pending := range uploads {
		if pending.done != nil {
			select {
			case <-pending.done:
			default:
				continue
			}
		}

		uploads[i] = upload

		return
	}
}

func cancelUpload(raw json.RawMessage, uploads []pendingUpload) {
	var args struct {
		ID string `json:"id"`
	}

	if sonic.ConfigStd.Unmarshal(raw, &args) != nil || args.ID == "" {
		return
	}

	for _, upload := range uploads {
		if upload.id == args.ID {
			upload.cancel()
		}
	}
}

// serveCommands answers the harness until it closes its end, which leaves.
func (b *Bridge) serveCommands(ctx context.Context, in io.Reader) {
	parsed := make(chan jsonlCommand, maxQueuedCommands)
	activity := make(chan *string, 1)

	go b.readCommands(ctx, in, parsed, activity)

	for {
		select {
		case <-ctx.Done():
			return
		case doing := <-activity:
			b.setActivity(ctx, doing)
		case c, open := <-parsed:
			switch {
			case !open || !c.malformed && c.Op == "leave":
				select {
				case doing := <-activity:
					b.setActivity(ctx, doing)
				default:
				}

				return
			case c.malformed:
				b.emitMalformedCommand()
			case c.cancel != nil:
				//nolint:contextcheck // readCommands derives this from the same session context.
				result := b.perform(c.ctx, c.command)
				c.cancel()
				b.emit(result)
			default:
				b.answer(ctx, c.command)
			}
		}
	}
}

func (b *Bridge) emitMalformedCommand() {
	b.emit(event{Type: "result", Error: "malformed command", Code: "MALFORMED"})
}

func (b *Bridge) serveDeskCommands(ctx context.Context, desk *Desk) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-desk.done:
			return
		case c := <-desk.commands:
			// A command can be ready to hand off when shutdown is already ready.
			select {
			case <-ctx.Done():
				return
			case <-desk.done:
				return
			default:
			}

			switch c.Op {
			case "leave":
				return
			case sendFilesOp:
				b.answerDeskUpload(ctx, c.caller, c.command)
			default:
				b.answer(ctx, c.command)
			}
		}
	}
}

func (b *Bridge) answerDeskUpload(ctx, caller context.Context, c command) {
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stop := context.AfterFunc(caller, cancel)
	defer stop()

	// AfterFunc runs asynchronously even when the caller is already gone.
	if caller.Err() != nil {
		cancel()
	}

	b.answer(requestCtx, c)
}

func (b *Bridge) answer(ctx context.Context, c command) {
	if c.Op == "activity" {
		if doing := parseActivity(c.Args); doing != nil {
			b.setActivity(ctx, doing)
		}

		return
	}

	b.emit(b.perform(ctx, c))
}

func (b *Bridge) perform(ctx context.Context, c command) event {
	result := event{Type: "result", ID: c.ID}

	data, err := b.ask(ctx, c)
	if err != nil {
		result.Error = err.Error()

		var refused *APIError
		if errors.As(err, &refused) {
			result.Code = refused.Code
		}

		return result
	}

	result.OK, result.Data = true, data

	return result
}

func (b *Bridge) ask(ctx context.Context, c command) (json.RawMessage, error) {
	switch c.Op {
	case "attachment":
		return b.attachment(ctx, c.Args)
	case sendFilesOp:
		return b.sendFiles(ctx, c.Args)
	case "publish":
		return b.publish(ctx, c.Args)
	case "document":
		return b.document(ctx, c.Args)
	case "identity":
		return b.Change(ctx, b.Session, c.Args)
	}

	op, known := operations[c.Op]
	if !known {
		return nil, &APIError{Message: "unknown operation", Code: "UNKNOWN_OPERATION"}
	}

	return b.Client.agent(ctx, b.credentials(), op.method, op.path, c.Args)
}

func parseActivity(raw json.RawMessage) *string {
	var args struct {
		Activity string `json:"activity"`
	}

	if sonic.ConfigStd.Unmarshal(raw, &args) != nil {
		return nil
	}

	return &args.Activity
}

// setActivity keeps what the session is doing and shows it.
func (b *Bridge) setActivity(ctx context.Context, doing *string) {
	b.doing.Store(doing)
	b.tellActivity(ctx)
}

// tellActivity is a hint, so a lost one is not reported. A new connection and
// the harness can tell at once, so whoever wrote what is old by now writes again.
func (b *Bridge) tellActivity(ctx context.Context) {
	conn, doing := b.conn.Load(), b.doing.Load()
	if conn == nil {
		return
	}

	for told := (*string)(nil); doing != told; doing = b.doing.Load() {
		//nolint:errcheck,gosec // It is told again on the next connection.
		write(ctx, conn, frame{Type: "agent:activity", AgentID: b.Session.AgentID, Activity: *doing})

		told = doing
	}
}

// leave revokes the session's credentials even though ctx has ended.
func (b *Bridge) leave(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaveGrace)
	defer cancel()

	//nolint:errcheck,gosec // The credentials end with this process, and Arena shows an agent whose connection closed as gone.
	b.Client.Leave(ctx, b.Session)
}

func (b *Bridge) credentials() agentCredentials {
	return agentCredentials{ID: b.Session.AgentID, Token: *b.token.Load()}
}

func (b *Bridge) emit(e event) {
	line, err := sonic.ConfigStd.Marshal(e)
	if err != nil {
		return
	}

	//nolint:errcheck,gosec // A harness that stopped reading also closed its commands, which ends the session.
	b.out.Write(append(line, '\n'))
}

func reply(to frame, kind string) frame {
	return frame{Type: kind, AgentID: to.AgentID, Seq: to.Seq, DeliveryID: to.DeliveryID}
}

func acknowledge(ctx context.Context, conn *websocket.Conn, in frame) error {
	if in.RequestID == "" {
		return nil
	}

	return write(ctx, conn, frame{Type: "rpc:ack", RequestID: in.RequestID})
}

func write(ctx context.Context, conn *websocket.Conn, message any) error {
	data, err := sonic.ConfigStd.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode a message for Arena: %w", err)
	}

	if err = conn.Write(ctx, websocket.MessageText, data); err != nil {
		return fmt.Errorf("write to Arena: %w", err)
	}

	return nil
}
