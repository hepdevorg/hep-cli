// Package mcpbridge bridges a coding harness's stdio MCP connection to a remote MCP
// Streamable HTTP endpoint. Each newline-delimited JSON-RPC message from the harness becomes
// one POST carrying a bearer credential the harness never sees; the server's JSON and
// Server-Sent Events answers come back as lines. Message bytes are forwarded as they are.
package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
)

const (
	maxLineBytes     = 4 << 20  // largest harness line the bridge forwards
	maxEventBytes    = 16 << 20 // largest server message (JSON body or SSE event)
	maxBufferedBytes = 64 << 20 // server message bytes held across every stream at once
	maxInFlight      = 32       // requests forwarded at once; more are answered busy
	notifyTimeout    = 30 * time.Second
	shutdownGrace    = 30 * time.Second // default Config.ShutdownGrace

	// listenMethod opens the long-lived stream of change notifications (2026-07-28).
	listenMethod = "subscriptions/listen"
)

// ErrSessionExpired ends Serve when the server no longer knows the session; the harness
// restarts the MCP server to open a new one.
var ErrSessionExpired = errors.New("the hepos MCP session expired")

// ErrCredentialChanged ends Serve when the token source gives a credential of another
// principal (a new sign-in, another workspace or key): what the bridge holds belongs to the
// first one, so the harness restarts the MCP server rather than continue under the other.
var ErrCredentialChanged = errors.New("hep's hepos credential changed to another sign-in")

var errOutput = errors.New("writing to the harness failed")

// Credential is a bearer credential (without "Bearer ") and its generation. The token source
// gives a new, higher generation whenever it publishes a different token, and only then:
// what the bridge learns from the server holds for one generation. Principal names whom the
// credential acts for (one sign-in, one key): a token rotated within it keeps it, and the
// bridge serves one principal only.
type Credential struct {
	Token      string
	Principal  string
	Generation uint64
}

// TokenSource returns the credential to send. rejected is 0, or the generation of a
// credential the server just refused (a 401): the source then returns a newer credential,
// one it already published since that generation if there is one (so concurrent refusals of
// one credential renew it once), or an error. The bridge keeps no copy of the token.
type TokenSource func(ctx context.Context, rejected uint64) (Credential, error)

// Refusal is a token source error whose message is safe to show the harness and its log: it
// names no secret and says what to do, such as a product the sign-in does not grant. Any
// other token source error is reported as a fixed message.
type Refusal struct{ Err error }

func (r *Refusal) Error() string { return r.Err.Error() }

func (r *Refusal) Unwrap() error { return r.Err }

// Config is how Serve reaches the remote MCP endpoint.
type Config struct {
	Token TokenSource
	// HTTP sends the requests. It must not follow redirects; the bridge adds no timeout to
	// streams.
	HTTP *http.Client
	// Log receives diagnostics: method names, HTTP status codes and fixed messages only.
	Log io.Writer
	// Endpoint is the MCP endpoint: an absolute https URL, or http for a loopback host.
	Endpoint string
	// UserAgent is sent on every request when set.
	UserAgent string
	// ShutdownGrace is how long requests still in flight when the harness's input ends may
	// take before they are cancelled (0: 30 s). Long-lived streams end at once.
	ShutdownGrace time.Duration
}

func (c *Config) validate() error {
	if c.Token == nil || c.HTTP == nil {
		return errors.New("mcpbridge: Token and HTTP are required")
	}

	endpoint, err := url.Parse(c.Endpoint)
	if err != nil || endpoint.Host == "" {
		return errors.New("mcpbridge: the endpoint must be an absolute URL")
	}

	switch endpoint.Scheme {
	case "https":
		return nil
	case "http":
		if loopback(endpoint.Hostname()) {
			return nil
		}
	}

	return errors.New("mcpbridge: the endpoint must use https (http only for a loopback host)")
}

func loopback(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// bridge is one Serve call. Every write to the harness or the log goes through out and the
// single writer goroutine, so lines never interleave.
type bridge struct {
	cfg Config
	// inputEnded is closed when the harness's input ends: the long-lived streams
	// (subscriptions/listen and the standalone GET) end with it.
	inputEnded chan struct{}
	out        chan output
	stop       chan struct{} // closed when the writer stops
	sem        chan struct{} // one slot per request in flight
	inflight   *xsync.Map[string, *call]
	tools      *xsync.Map[string, learnedTool] // x-mcp-header annotations by tool name
	published  atomic.Uint64                   // the highest credential generation sent
	session    atomic.Pointer[boundSession]
	initialize atomic.Pointer[[]byte] // the harness's initialize request, to reopen a session
	rebinding  atomic.Pointer[rebind] // the reopening of the session in progress, if any
	principal  atomic.Pointer[string] // the principal of the first credential, which Serve keeps
	// subscriptions are the harness's resources/subscribe requests by URI, restored in a
	// reopened session.
	subscriptions *xsync.Map[string, []byte]
	// subscriptionsChanged counts accepted subscription changes, so a reopen sees one
	// made while it ran; requestIDs numbers the bridge's own requests.
	subscriptionsChanged atomic.Uint64
	requestIDs           atomic.Uint64
	version              atomic.Pointer[string] // negotiated by initialize
	cancel               context.CancelCauseFunc
	mem                  *budget
	wg                   sync.WaitGroup // every goroutine but the reader and writer
	calls                sync.WaitGroup // the requests in flight
	listening            atomic.Bool
}

// call is one cancellable request in flight; its entry in inflight is compared by pointer.
type call struct {
	cancel context.CancelFunc
}

// sent records that a request carries credential generation gen.
func (b *bridge) sent(gen uint64) {
	for {
		current := b.published.Load()
		if gen <= current || b.published.CompareAndSwap(current, gen) {
			return
		}
	}
}

// output is one line for the harness, or one diagnostic for the log when log is set.
type output struct {
	text string
	line []byte
	log  bool
}

type inbound struct {
	line    []byte
	tooLong bool
}

// Serve relays the harness's messages on in to cfg.Endpoint and the server's messages to
// out, one JSON-RPC message per line, until in ends or ctx is done; then it closes the
// session and returns nil. It returns ErrSessionExpired when the server dropped the session.
func Serve(ctx context.Context, cfg Config, in io.Reader, out io.Writer) error {
	if err := cfg.validate(); err != nil {
		return err
	}

	if cfg.Log == nil {
		cfg.Log = io.Discard
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	callCtx, stopCalls := context.WithCancel(ctx)
	defer stopCalls()

	b := &bridge{
		cfg:           cfg,
		inputEnded:    make(chan struct{}),
		out:           make(chan output),
		stop:          make(chan struct{}),
		sem:           make(chan struct{}, maxInFlight),
		inflight:      xsync.NewMap[string, *call](),
		tools:         xsync.NewMap[string, learnedTool](),
		subscriptions: xsync.NewMap[string, []byte](),
		cancel:        cancel,
		mem:           &budget{limit: maxBufferedBytes},
	}

	writerDone := make(chan struct{})
	go b.writeLoop(out, writerDone)

	// The reader is not waited for: a read from in cannot be interrupted, and the process
	// exits after Serve returns.
	lines := make(chan inbound)
	go b.readLoop(ctx, in, lines)

	b.dispatchLoop(ctx, callCtx, lines)

	// At the end of stdin long-lived streams end at once; the requests already sent get the
	// grace to answer, then are cancelled. ctx done cancels everything.
	close(b.inputEnded)
	b.awaitCalls(stopCalls)

	cause := context.Cause(ctx)

	cancel(nil)
	b.wg.Wait()

	// A session the server dropped, or one of another principal, is not closed.
	ended := errors.Is(cause, ErrSessionExpired) || errors.Is(cause, ErrCredentialChanged)
	if !ended {
		b.closeSession(ctx)
	}

	close(b.stop)
	<-writerDone

	if ended || errors.Is(cause, errOutput) {
		return cause
	}

	return nil
}

// awaitCalls waits for the requests in flight, cancelling them once the grace is over.
func (b *bridge) awaitCalls(stopCalls context.CancelFunc) {
	done := make(chan struct{})

	go func() {
		b.calls.Wait()
		close(done)
	}()

	grace := b.cfg.ShutdownGrace
	if grace <= 0 {
		grace = shutdownGrace
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-done:
	case <-timer.C:
		stopCalls()
		<-done
	}
}

// dispatchLoop dispatches the harness's lines until they end or ctx is done; the requests
// run under callCtx.
func (b *bridge) dispatchLoop(ctx, callCtx context.Context, lines <-chan inbound) {
	for {
		select {
		case <-ctx.Done():
			return
		case in, ok := <-lines:
			if !ok {
				return
			}

			b.dispatch(callCtx, in)
		}
	}
}

// untilInputEnds is ctx, also cancelled once the harness's input ends.
func (b *bridge) untilInputEnds(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)

	go func() {
		select {
		case <-b.inputEnded:
			cancel()
		case <-ctx.Done():
		}
	}()

	return ctx, cancel
}

// dispatch forwards one harness line. Requests run concurrently so a long tool call blocks
// nothing else, up to maxInFlight; one more is answered busy at once, so reading never
// stalls on the server. Notifications and responses go out in order, before the next line
// is read, each within notifyTimeout.
func (b *bridge) dispatch(ctx context.Context, in inbound) {
	if in.tooLong {
		b.refuseOversized(ctx, in.line)

		return
	}

	msg := parseMessage(in.line)
	if !msg.request() {
		b.notify(ctx, &msg)

		return
	}

	select {
	case b.sem <- struct{}{}:
	default:
		b.logf("hep mcp: %s: refused: %d requests already in flight", msg.logName(), maxInFlight)
		b.emit(ctx, errorLines(&msg, codeUpstream, msgBusy))

		return
	}

	callCtx, endCall := ctx, context.CancelFunc(func() {})
	if msg.method == listenMethod {
		callCtx, endCall = b.untilInputEnds(ctx)
	}

	var own *call

	// A request of protocol 2026-07-28 or later is cancelled by closing its stream, which
	// ending its HTTP request does.
	if key, ok := canonicalID(msg.id); ok && !msg.batch && b.versionOf(&msg) >= standardHeadersVersion {
		own = &call{}

		var reqCtx context.Context

		reqCtx, own.cancel = context.WithCancel(callCtx)
		if _, loaded := b.inflight.LoadOrStore(key, own); loaded {
			// The id is in flight already: the harness's cancellation names the first.
			own.cancel()

			own = nil
		} else {
			callCtx, msg.call, msg.key = reqCtx, own, key
		}
	}

	b.calls.Go(func() {
		defer func() { <-b.sem }()
		defer endCall()

		if own != nil {
			defer own.cancel()
			defer b.retire(&msg)
		}

		b.forward(callCtx, &msg)
	})
}

// retire removes msg's entry from inflight if it is still msg's, before its final answer is
// written: a cancellation after it has nothing left to cancel.
func (b *bridge) retire(msg *message) {
	if msg.call == nil {
		return
	}

	b.inflight.Compute(msg.key, func(old *call, loaded bool) (*call, xsync.ComputeOp) {
		if loaded && old == msg.call {
			return nil, xsync.DeleteOp
		}

		return old, xsync.CancelOp
	})
}

// notify forwards a notification or response. A cancellation of a request of protocol
// 2026-07-28 or later is not sent: it ends that request's HTTP request, which is how the
// protocol cancels over Streamable HTTP.
func (b *bridge) notify(ctx context.Context, msg *message) {
	if msg.method == cancelledMethod {
		if key, ok := canonicalID(msg.cancels); ok {
			if running, found := b.inflight.LoadAndDelete(key); found {
				running.cancel()

				return
			}
		}

		if b.versionOf(msg) >= standardHeadersVersion {
			return
		}
	}

	sendCtx, cancel := context.WithTimeout(ctx, notifyTimeout)
	ok := b.forward(sendCtx, msg)

	cancel()

	if ok && msg.method == "notifications/initialized" {
		b.maybeListen(ctx)
	}
}

// versionOf is the protocol version msg is sent under: its own, else the negotiated one.
func (b *bridge) versionOf(msg *message) string {
	if msg.version != "" {
		return msg.version
	}

	return b.negotiated()
}

func (b *bridge) refuseOversized(ctx context.Context, prefix []byte) {
	id, method := oversizedID(prefix)
	b.logf("hep mcp: %s: refused a message over 4 MiB", logName(method))

	if id != nil {
		b.emit(ctx, errorResponse(id, codeInvalidRequest, msgTooLarge))
	}
}

func (b *bridge) readLoop(ctx context.Context, in io.Reader, lines chan<- inbound) {
	defer close(lines)

	reader := bufio.NewReaderSize(in, 64<<10)

	for {
		line, tooLong, err := readLine(reader, maxLineBytes)
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 || tooLong {
			select {
			case lines <- inbound{line: trimmed, tooLong: tooLong}:
			case <-ctx.Done():
				return
			}
		}

		if err != nil {
			if !errors.Is(err, io.EOF) {
				b.logf("hep mcp: reading the harness's messages failed")
			}

			return
		}
	}
}

func (b *bridge) writeLoop(w io.Writer, done chan<- struct{}) {
	defer close(done)

	failed := false

	for {
		select {
		case <-b.stop:
			return
		case item := <-b.out:
			if item.log {
				fmt.Fprint(b.cfg.Log, item.text)

				continue
			}

			if failed {
				continue
			}

			if _, err := w.Write(item.line); err != nil {
				failed = true

				b.cancel(fmt.Errorf("%w: %w", errOutput, err))
			}
		}
	}
}

// emit queues one line (newline included) for the harness. It gives up when the bridge is
// shutting down.
func (b *bridge) emit(ctx context.Context, line []byte) {
	select {
	case b.out <- output{line: line}:
	case <-ctx.Done():
	case <-b.stop:
	}
}

// logf queues one diagnostic line. Callers pass only method names, status codes and fixed
// text.
func (b *bridge) logf(format string, args ...any) {
	select {
	case b.out <- output{text: fmt.Sprintf(format+"\n", args...), log: true}:
	case <-b.stop:
	}
}

func (b *bridge) currentSession() string {
	if s := b.session.Load(); s != nil {
		return s.id
	}

	return ""
}

func (b *bridge) negotiated() string {
	if v := b.version.Load(); v != nil {
		return *v
	}

	return ""
}
