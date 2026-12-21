package mcpbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/bytedance/sonic"
)

const (
	headerSession     = "Mcp-Session-Id"
	headerVersion     = "Mcp-Protocol-Version"
	headerMethod      = "Mcp-Method"
	headerName        = "Mcp-Name"
	headerLastEventID = "Last-Event-ID"

	// standardHeadersVersion is the first protocol version whose requests carry Mcp-Method
	// and Mcp-Name, and which has no sessions or standalone stream.
	standardHeadersVersion = "2026-07-28"

	mediaJSON = "application/json"
	mediaSSE  = "text/event-stream"

	closeTimeout   = 5 * time.Second
	resumeAttempts = 5
	firstRetry     = time.Second
	maxRetry       = 30 * time.Second
	drainLimit     = 64 << 10
)

// errNoCredential: the token source had no credential to give. Its own error is not kept; it
// could name more than the log may show.
var errNoCredential = errors.New("no usable credential")

// requestBuilder builds one attempt's request; gen is the generation of the credential the
// attempt sends, and session the session it carries ("" for none).
type requestBuilder func(ctx context.Context, gen uint64, session string) (*http.Request, error)

// send performs one authenticated request, renewing the credential once after a 401, or a
// 403 access_denied: the server knows the token but refuses what it grants (a
// product the workspace turned off), which a fresh token tells apart; so is a
// session reopen refused that way. A renewal the token source refuses (the sign-in no longer
// grants the product) ends Serve.
// It returns the session the answered attempt carried.
func (b *bridge) send(ctx context.Context, mode sessionMode, build requestBuilder) (*http.Response, string, error) {
	resp, session, gen, err := b.attempt(ctx, mode, build, 0)

	switch {
	case errors.Is(err, errReopenRefused):
		// The session's reopen under this credential was refused the same way.
	case err != nil || !renewable(resp):
		return resp, session, err
	default:
		drain(resp)
	}

	resp, session, _, err = b.attempt(ctx, mode, build, gen)

	return resp, session, err
}

// attempt sends one request under the credential the token source gives; rejected is the
// generation of the credential the server just refused, or 0.
func (b *bridge) attempt(
	ctx context.Context,
	mode sessionMode,
	build requestBuilder,
	rejected uint64,
) (_ *http.Response, session string, gen uint64, _ error) {
	cred, err := b.credential(ctx, rejected)
	if err != nil {
		return nil, "", 0, err
	}

	b.sent(cred.Generation)

	if session, err = b.sessionFor(ctx, cred, mode); err != nil {
		return nil, "", cred.Generation, err
	}

	req, err := build(ctx, cred.Generation, session)
	if err != nil {
		return nil, "", cred.Generation, err
	}

	req.Header.Set("Authorization", "Bearer "+cred.Token)

	if b.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", b.cfg.UserAgent)
	}

	resp, err := b.cfg.HTTP.Do(req)
	if err != nil {
		return nil, "", cred.Generation, err
	}

	if opened := resp.Header.Get(headerSession); opened != "" {
		b.bind(opened, cred.Generation)
	}

	return resp, session, cred.Generation, nil
}

// credential asks the token source for the credential to send. One older than the
// credential the session was opened under (read before it was published) is asked for
// again. A Refusal is kept for the harness; any other error is errNoCredential, whose
// message names nothing of the source's own.
func (b *bridge) credential(ctx context.Context, rejected uint64) (Credential, error) {
	cred, err := b.cfg.Token(ctx, rejected)
	if current := b.session.Load(); err == nil && current != nil && cred.Generation < current.gen {
		cred, err = b.cfg.Token(ctx, 0)
	}

	var refusal *Refusal

	switch {
	case errors.Is(err, ErrCredentialChanged):
		return Credential{}, errPrincipalChanged
	case errors.As(err, &refusal):
		return Credential{}, refusal
	case err != nil || cred.Token == "":
		return Credential{}, errNoCredential
	}

	// Serve keeps the principal of its first credential: one of another (a new sign-in,
	// perhaps of another workspace) never gets this session's requests, and the caller ends
	// Serve (ErrCredentialChanged).
	principal := cred.Principal
	if !b.principal.CompareAndSwap(nil, &principal) && *b.principal.Load() != principal {
		return Credential{}, errPrincipalChanged
	}

	return cred, nil
}

func setSessionHeaders(header http.Header, session, version string) {
	if session != "" {
		header.Set(headerSession, session)
	}

	if version != "" {
		header.Set(headerVersion, version)
	}
}

// forward POSTs one harness message and relays the answer. It reports whether the server
// accepted the message (a 2xx answer).
func (b *bridge) forward(ctx context.Context, msg *message) bool {
	version := b.versionOf(msg)
	modern := version >= standardHeadersVersion

	// A subscription is not sent while the session is being reopened (the new one would
	// lack it), and holds off a reopen while it is in flight.
	if msg.method == "resources/subscribe" {
		if !b.beginSubscribe() {
			b.restart(ctx, msg)

			return false
		}

		msg.subscribing = true

		defer b.settleSubscribe(msg)
	}

	// The harness's initialize opens the session; the bridge keeps it to open another one
	// under a renewed credential.
	mode := sessionReopen

	if msg.method == "initialize" {
		raw := bytes.Clone(msg.raw)
		b.initialize.Store(&raw)

		mode = sessionAsIs
	}

	resp, session, err := b.send(
		ctx,
		mode,
		func(ctx context.Context, gen uint64, session string) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.cfg.Endpoint, bytes.NewReader(msg.raw))
			if err != nil {
				return nil, err
			}

			msg.gen, msg.session = gen, session

			req.Header.Set("Content-Type", mediaJSON)
			req.Header.Set("Accept", mediaJSON+", "+mediaSSE)
			setSessionHeaders(req.Header, session, version)

			// The request metadata headers: requests and notifications only. The tool's
			// Mcp-Param headers are the ones learnt with this attempt's credential; a tool
			// learnt with another one is not sent blind (its schema may differ).
			if modern && msg.method != "" {
				params, err := b.paramHeaders(msg, gen)
				if err != nil {
					return nil, err
				}

				req.Header.Set(headerMethod, msg.method)

				if msg.name != "" {
					req.Header.Set(headerName, encodeHeaderValue(msg.name))
				}

				for _, param := range params {
					req.Header.Set(param[0], param[1])
				}
			}

			return req, nil
		},
	)

	name := msg.logName()

	if err != nil {
		var refusal *Refusal

		switch {
		case errors.Is(err, errPrincipalChanged):
			// Answered before Serve ends, which would drop the answer.
			b.logf("hep mcp: %s: hep's hepos sign-in changed; the MCP server must restart", name)
			b.fail(context.WithoutCancel(ctx), msg, codeCredential, msgPrincipalChanged)
			b.cancel(ErrCredentialChanged)
		case errors.Is(err, errSubscribed):
			b.restart(ctx, msg)
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			b.logf("hep mcp: %s: hepos did not answer in time", name)
		case ctx.Err() != nil:
		case errors.As(err, &refusal):
			// Only a new sign-in can lift it: answered before Serve ends, which
			// it ends, so the harness learns why and starts the server again.
			b.logf("hep mcp: %s: %s", name, refusal.Error())
			b.fail(context.WithoutCancel(ctx), msg, codeCredential, refusal.Error())
			b.cancel(refusal)
		case errors.Is(err, errNoCredential):
			b.logf("hep mcp: %s: no usable hepos credential", name)
			b.fail(ctx, msg, codeCredential, msgSignedOut)
		case errors.Is(err, errStale):
			b.logf("hep mcp: %s: the hepos credential changed while sending", name)
			b.fail(ctx, msg, codeUpstream, msgStale)
		case errors.Is(err, errReopen):
			b.logf("hep mcp: %s: could not reopen the hepos session under the renewed credential", name)
			b.fail(ctx, msg, codeUpstream, msgReopen)
		case errors.Is(err, errToolsStale):
			b.logf("hep mcp: %s: the tool was listed with another hepos credential", name)
			b.fail(ctx, msg, codeUpstream, msgToolsStale)
		case errors.Is(err, errParamTooLarge):
			b.logf("hep mcp: %s: refused an argument too large for its Mcp-Param header", name)
			b.fail(ctx, msg, codeInvalidRequest, msgParamTooLarge)
		default:
			b.logf("hep mcp: %s: hepos is unreachable", name)
			b.fail(ctx, msg, codeUpstream, msgUnreachable)
		}

		return false
	}

	defer drain(resp)

	switch status := resp.StatusCode; {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		b.logf("hep mcp: %s: hepos refused the credential (HTTP %d)", name, status)
		b.fail(ctx, msg, codeCredential, msgRefused)
	case b.expired(ctx, msg, status, session):
	case status < 200 || status > 299:
		b.logf("hep mcp: %s: hepos answered HTTP %d", name, status)
		b.fail(ctx, msg, codeUpstream, fmt.Sprintf("hepos answered HTTP %d", status))
	default:
		b.relayAnswer(ctx, msg, resp)

		return true
	}

	return false
}

// expired reports whether status, the answer to a request that carried session, says the
// server no longer knows the session (404): it answers msg (nil for the standalone stream)
// and ends Serve with ErrSessionExpired.
func (b *bridge) expired(ctx context.Context, msg *message, status int, session string) bool {
	if status != http.StatusNotFound || session == "" {
		return false
	}

	name := "standalone stream"
	if msg != nil {
		name = msg.logName()
		b.fail(ctx, msg, codeUpstream, msgSessionExpired)
	}

	b.logf("hep mcp: %s: the hepos session expired (HTTP %d)", name, status)
	b.cancel(ErrSessionExpired)

	return true
}

func (m *message) logName() string {
	if m.batch {
		return "batch"
	}

	return logName(m.method)
}

// fail answers every request in msg with a JSON-RPC error; other messages get nothing.
func (b *bridge) fail(ctx context.Context, msg *message, code int, text string) {
	if msg.request() {
		b.answer(ctx, msg, errorLines(msg, code, text))
	}
}

// answer writes the final line for msg, retiring its request first so a cancellation that
// arrives after it cancels nothing, and settling its subscription so the harness's next
// request sees whether the server accepted it.
func (b *bridge) answer(ctx context.Context, msg *message, line []byte) {
	b.retire(msg)
	b.settleSubscribe(msg)
	b.emit(ctx, line)
}

// relayAnswer relays a 2xx answer to msg: nothing, one JSON body or an event stream.
func (b *bridge) relayAnswer(ctx context.Context, msg *message, resp *http.Response) {
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return
	}

	switch mediaType(resp) {
	case mediaSSE:
		b.relayStream(ctx, msg, resp.Body)
	case mediaJSON:
		body, release, err := readBody(resp.Body, b.mem)
		defer release()

		switch {
		case ctx.Err() != nil:
		case errors.Is(err, errEventTooLarge):
			// Not read further: what is left of it is dropped with the connection.
			closeBody(resp.Body)
			b.logf("hep mcp: %s: dropped a hepos answer over the size limit", msg.logName())
			b.fail(ctx, msg, codeUpstream, msgAnswerTooLarge)
		case err != nil:
			b.logf("hep mcp: %s: reading the hepos answer failed", msg.logName())
			b.fail(ctx, msg, codeUpstream, msgUnreachable)
		case len(bytes.TrimSpace(body)) > 0:
			answered, data := b.observe(msg, body)
			if answered {
				b.answer(ctx, msg, outputLine(data))
			} else {
				b.emit(ctx, outputLine(data))
			}
		}
	default:
		// An empty answer of any type is an acceptance.
		if _, err := io.ReadFull(resp.Body, make([]byte, 1)); errors.Is(err, io.EOF) {
			return
		}

		b.logf("hep mcp: %s: hepos answered with an unexpected content type", msg.logName())
		b.fail(ctx, msg, codeUpstream, msgUnexpectedType)
	}
}

// observe reports whether data answers msg, and returns it as the harness gets it: a
// tools/list answer of protocol 2026-07-28 or later teaches the bridge the tools'
// x-mcp-header arguments and loses the tools whose annotations are invalid. It records the
// protocol version an initialize answer negotiated before the harness can send its next
// message, and whether the server accepted a resource subscription (a result, not an
// error).
func (b *bridge) observe(msg *message, data []byte) (bool, []byte) {
	ok, version := answers(msg, data)
	if version != "" {
		b.version.Store(&version)
	}

	if ok && msg.method == "tools/list" && b.versionOf(msg) >= standardHeadersVersion {
		data = b.learnTools(data, msg.gen)
	}

	if ok && msg.method == "resources/subscribe" {
		_, msg.accepted = result(data, msg.id)
	}

	return ok, data
}

// relayStream relays the events answering msg. A stream that ends before the answer resumes
// from its last event id when the server gave one; otherwise the request gets an error. A
// stream refused for its size is closed at once and not resumed, and neither is one whose
// last delivered event's id could not be kept (resuming would repeat that event).
func (b *bridge) relayStream(ctx context.Context, msg *message, body io.ReadCloser) {
	state := streamState{mem: b.mem}
	defer state.release()

	answered, refused := b.relayEvents(ctx, msg, body, &state)
	if answered || len(msg.id) == 0 {
		return
	}

	for attempt := 0; !answered && !refused && !state.lost && state.lastEventID != "" &&
		attempt < resumeAttempts; attempt++ {
		if !wait(ctx, retryDelay(&state, firstRetry)) {
			return
		}

		var again bool

		answered, again, refused = b.resume(ctx, msg, &state)
		if !again {
			break
		}
	}

	switch {
	case answered || ctx.Err() != nil:
	case refused:
		b.fail(ctx, msg, codeUpstream, msgAnswerTooLarge)
	case state.lost:
		b.logf("hep mcp: %s: hepos closed the stream, which cannot be resumed", msg.logName())
		b.fail(ctx, msg, codeUpstream, msgUnresumable)
	default:
		b.logf("hep mcp: %s: hepos closed the stream before it answered", msg.logName())
		b.fail(ctx, msg, codeUpstream, msgStreamClosed)
	}
}

// resume reopens msg's stream with GET and Last-Event-ID, within the session and under the
// credential generation of the attempt that opened it: a stream (and its event ids) belongs
// to that session, so once either changed it is not resumed. again reports whether another
// try could help.
func (b *bridge) resume(ctx context.Context, msg *message, state *streamState) (answered, again, refused bool) {
	get := b.getRequest(state.lastEventID, b.versionOf(msg))
	gen, opened := msg.gen, msg.session

	resp, session, err := b.send(ctx, sessionBound, func(ctx context.Context, attempt uint64, session string) (
		*http.Request, error,
	) {
		if attempt != gen || session != opened {
			return nil, errRebound
		}

		return get(ctx, attempt, session)
	})
	if err != nil {
		if errors.Is(err, errPrincipalChanged) {
			b.cancel(ErrCredentialChanged)
		}

		var refusal *Refusal
		if errors.As(err, &refusal) {
			b.logf("hep mcp: %s: %s", msg.logName(), refusal.Error())
			b.fail(context.WithoutCancel(ctx), msg, codeCredential, refusal.Error())
			b.cancel(refusal)

			return true, false, false
		}

		return false, ctx.Err() == nil && !errors.Is(err, errNoCredential) && !errors.Is(err, errRebound) &&
			!errors.Is(err, errPrincipalChanged), false
	}

	defer drain(resp)

	if b.expired(ctx, msg, resp.StatusCode, session) {
		// Answered: the request has its error.
		return true, false, false
	}

	if resp.StatusCode != http.StatusOK || mediaType(resp) != mediaSSE {
		return false, resp.StatusCode >= http.StatusInternalServerError, false
	}

	answered, refused = b.relayEvents(ctx, msg, resp.Body, state)

	return answered, !refused, refused
}

// relayEvents writes each message event of body as a line until the stream ends, and
// reports whether one of them answered msg (nil for the standalone stream), and whether the
// stream was refused for an event over the size limit: its body is closed then, unread.
func (b *bridge) relayEvents(
	ctx context.Context,
	msg *message,
	body io.ReadCloser,
	state *streamState,
) (answered, refused bool) {
	events := newSSEReader(body, state)
	defer events.close()

	for {
		data, err := events.next()
		if err != nil {
			if errors.Is(err, errEventTooLarge) {
				closeBody(body)

				name := "standalone stream"
				if msg != nil {
					name = msg.logName()
				}

				b.logf("hep mcp: %s: dropped a hepos stream with an event over the size limit", name)

				return answered, true
			}

			return answered, false
		}

		ok, line := b.observe(msg, data)
		if ok {
			answered = true

			b.answer(ctx, msg, outputLine(line))

			continue
		}

		b.emit(ctx, outputLine(line))
	}
}

// getRequest builds a GET for the stream of the attempt's session (the standalone one when
// lastEventID is empty).
func (b *bridge) getRequest(lastEventID, version string) requestBuilder {
	return func(ctx context.Context, _ uint64, session string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.cfg.Endpoint, http.NoBody)
		if err != nil {
			return nil, err
		}

		req.Header.Set("Accept", mediaSSE)
		setSessionHeaders(req.Header, session, version)

		if lastEventID != "" {
			req.Header.Set(headerLastEventID, lastEventID)
		}

		return req, nil
	}
}

// maybeListen opens the standalone GET stream once a session of a protocol before
// standardHeadersVersion is initialized. It lasts until the harness's input ends.
func (b *bridge) maybeListen(ctx context.Context) {
	version := b.negotiated()
	if version == "" || version >= standardHeadersVersion || b.currentSession() == "" ||
		!b.listening.CompareAndSwap(false, true) {
		return
	}

	ctx, stop := b.untilInputEnds(ctx)

	b.wg.Go(func() {
		defer stop()

		b.listen(ctx)
	})
}

// listen relays the standalone stream's server messages, reconnecting with backoff when it
// drops, until ctx is done. A server without the stream (405, or any 4xx) is left alone.
func (b *bridge) listen(ctx context.Context) {
	state := streamState{mem: b.mem}
	defer state.release()

	backoff := firstRetry

	// The session the stream's cursor belongs to: a session reopened under a renewed
	// credential starts its stream over.
	var streamSession string

	for {
		resp, session, err := b.send(ctx, sessionReopen, func(ctx context.Context, gen uint64, session string) (
			*http.Request, error,
		) {
			cursor := state.lastEventID
			if session != streamSession {
				cursor = ""
			}

			return b.getRequest(cursor, b.negotiated())(ctx, gen, session)
		})
		if err == nil && session != streamSession {
			state.release()

			streamSession = session
		}

		var refusal *Refusal

		switch {
		case err != nil:
			if ctx.Err() != nil {
				return
			}

			if errors.As(err, &refusal) {
				b.logf("hep mcp: standalone stream: %s", refusal.Error())
				b.cancel(refusal)

				return
			}

			if errors.Is(err, errNoCredential) {
				b.logf("hep mcp: standalone stream: no usable hepos credential")

				return
			}

			if errors.Is(err, errPrincipalChanged) {
				b.logf("hep mcp: standalone stream: hep's hepos sign-in changed; the MCP server must restart")
				b.cancel(ErrCredentialChanged)

				return
			}

			if errors.Is(err, errSubscribed) {
				b.logf("hep mcp: standalone stream: the hepos credential was renewed under resource " +
					"subscriptions; the MCP server must restart")
				b.cancel(ErrSessionExpired)

				return
			}

			b.logf("hep mcp: standalone stream: hepos is unreachable")
		case b.expired(ctx, nil, resp.StatusCode, session):
			drain(resp)

			return
		case resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < http.StatusInternalServerError:
			drain(resp)

			return
		case resp.StatusCode != http.StatusOK || mediaType(resp) != mediaSSE:
			b.logf("hep mcp: standalone stream: hepos answered HTTP %d", resp.StatusCode)
			drain(resp)
		default:
			b.relayEvents(ctx, nil, resp.Body, &state)
			drain(resp)

			// Without a usable cursor the stream starts over, from what the server
			// sends next.
			if state.lost {
				b.logf("hep mcp: standalone stream: reconnecting without its last event id")
				state.release()
			}

			backoff = firstRetry
		}

		if !wait(ctx, retryDelay(&state, backoff)) {
			return
		}

		backoff = min(backoff*2, maxRetry)
	}
}

// closeSession ends the session with DELETE, best effort, even after ctx is done. A session
// the credential the bridge would send did not open is left to expire.
func (b *bridge) closeSession(ctx context.Context) {
	if b.currentSession() == "" {
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()

	version := b.negotiated()

	resp, _, err := b.send(
		ctx,
		sessionBound,
		func(ctx context.Context, _ uint64, session string) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, b.cfg.Endpoint, http.NoBody)
			if err != nil {
				return nil, err
			}

			setSessionHeaders(req.Header, session, version)

			return req, nil
		},
	)
	if errors.Is(err, errRebound) {
		return
	}

	if err != nil {
		b.logf("hep mcp: closing the hepos session failed")

		return
	}

	drain(resp)

	if resp.StatusCode > 299 && resp.StatusCode != http.StatusMethodNotAllowed &&
		resp.StatusCode != http.StatusNotFound {
		b.logf("hep mcp: closing the hepos session: hepos answered HTTP %d", resp.StatusCode)
	}
}

func mediaType(resp *http.Response) string {
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}

	return media
}

func retryDelay(state *streamState, fallback time.Duration) time.Duration {
	if state.retry > 0 {
		return state.retry
	}

	return fallback
}

// wait pauses for d, or reports false when ctx ends first.
func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// closeBody closes a body the bridge refused without reading the rest: the connection goes
// with it, which is cheaper than draining what the bridge would not hold. A drain after it
// reads nothing.
func closeBody(body io.Closer) {
	if err := body.Close(); err != nil {
		return
	}
}

// drain reads a little of a body the bridge is done with, so its connection can be reused,
// and closes it. A failure only costs that reuse.
// deniedLimit bounds how much of a 403 is read to find its problem code.
const deniedLimit = 4 << 10

// renewable reports whether resp refuses the credential in a way a fresh one may not be
// refused: a 401, or a 403 whose problem (RFC 9457) code is access_denied. A 403's body is
// peeked and kept for whoever reads it next.
func renewable(resp *http.Response) bool {
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
	default:
		return false
	}

	peeked, err := io.ReadAll(io.LimitReader(resp.Body, deniedLimit))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(peeked), resp.Body), resp.Body}

	if err != nil {
		return false
	}

	var problem struct {
		Code string `json:"code"`
	}

	return sonic.Unmarshal(peeked, &problem) == nil && problem.Code == "access_denied"
}

func drain(resp *http.Response) {
	_, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimit))
	if closeErr := resp.Body.Close(); closeErr != nil || copyErr != nil {
		return
	}
}
