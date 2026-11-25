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
)

// ErrSessionExpired ends Serve when the server no longer knows the session; the harness
// restarts the MCP server to open a new one.
var ErrSessionExpired = errors.New("the hepos MCP session expired")

var errOutput = errors.New("writing to the harness failed")

// Config is how Serve reaches the remote MCP endpoint.
type Config struct {
	// Token returns the bearer credential (without "Bearer "). After a 401 it is called with
	// renew set and must return a fresh one or an error. The bridge keeps no copy.
	Token func(ctx context.Context, renew bool) (string, error)
	// HTTP sends the requests. It must not follow redirects; the bridge adds no timeout to
	// streams.
	HTTP *http.Client
	// Log receives diagnostics: method names, HTTP status codes and fixed messages only.
	Log io.Writer
	// Endpoint is the MCP endpoint: an absolute https URL, or http for a loopback host.
	Endpoint string
	// UserAgent is sent on every request when set.
	UserAgent string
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
	cfg       Config
	out       chan output
	stop      chan struct{} // closed when the writer stops
	sem       chan struct{} // one slot per request in flight
	inflight  *xsync.Map[string, context.CancelFunc]
	session   atomic.Pointer[string]
	version   atomic.Pointer[string] // negotiated by initialize
	cancel    context.CancelCauseFunc
	mem       *budget
	wg        sync.WaitGroup // every goroutine but the reader and writer
	calls     sync.WaitGroup // the requests in flight
	listening atomic.Bool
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

	b := &bridge{
		cfg:      cfg,
		out:      make(chan output),
		stop:     make(chan struct{}),
		sem:      make(chan struct{}, maxInFlight),
		inflight: xsync.NewMap[string, context.CancelFunc](),
		cancel:   cancel,
		mem:      &budget{limit: maxBufferedBytes},
	}

	writerDone := make(chan struct{})
	go b.writeLoop(out, writerDone)

	// The reader is not waited for: a read from in cannot be interrupted, and the process
	// exits after Serve returns.
	lines := make(chan inbound)
	go b.readLoop(ctx, in, lines)

	b.dispatchLoop(ctx, lines)

	// At the end of stdin the requests already sent still answer (a harness
	// that wants them gone stops the process); ctx done cancels them.
	b.calls.Wait()

	cause := context.Cause(ctx)

	cancel(nil)
	b.wg.Wait()

	if !errors.Is(cause, ErrSessionExpired) {
		b.closeSession(ctx)
	}

	close(b.stop)
	<-writerDone

	if errors.Is(cause, ErrSessionExpired) || errors.Is(cause, errOutput) {
		return cause
	}

	return nil
}

func (b *bridge) dispatchLoop(ctx context.Context, lines <-chan inbound) {
	for {
		select {
		case <-ctx.Done():
			return
		case in, ok := <-lines:
			if !ok {
				return
			}

			b.dispatch(ctx, in)
		}
	}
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

	callCtx, key := ctx, ""

	// A request of protocol 2026-07-28 or later is cancelled by closing its stream, which
	// ending its HTTP request does.
	if !msg.batch && b.versionOf(&msg) >= standardHeadersVersion {
		var cancel context.CancelFunc

		callCtx, cancel = context.WithCancel(ctx)
		if _, loaded := b.inflight.LoadOrStore(idKey(msg.id), cancel); loaded {
			// The id is in flight already: the harness's cancellation names the first.
			cancel()

			callCtx = ctx
		} else {
			key = idKey(msg.id)
		}
	}

	b.calls.Go(func() {
		defer func() { <-b.sem }()

		if key != "" {
			defer func() {
				if cancel, ok := b.inflight.LoadAndDelete(key); ok {
					cancel()
				}
			}()
		}

		b.forward(callCtx, &msg)
	})
}

// notify forwards a notification or response. A cancellation of a request of protocol
// 2026-07-28 or later is not sent: it ends that request's HTTP request, which is how the
// protocol cancels over Streamable HTTP.
func (b *bridge) notify(ctx context.Context, msg *message) {
	if msg.method == cancelledMethod {
		if cancel, ok := b.inflight.LoadAndDelete(idKey(msg.cancels)); ok {
			cancel()

			return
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

// idKey is the map key of a JSON-RPC id.
func idKey(id []byte) string {
	return string(bytes.TrimSpace(id))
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
		return *s
	}

	return ""
}

func (b *bridge) negotiated() string {
	if v := b.version.Load(); v != nil {
		return *v
	}

	return ""
}
