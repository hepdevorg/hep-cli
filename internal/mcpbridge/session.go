package mcpbridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// A session (protocols before 2026-07-28) belongs to the credential that opened it: hepos
// binds it to the bearer, and answers a request carrying it under another bearer with a
// JSON-RPC error. A new credential is therefore a reconnect boundary: before the first
// request under it, the bridge opens a new session with the harness's own initialize
// request and the initialized notification, and every later request carries that session.
//
// A reopened session lacks the harness's resource subscriptions, so a session that holds
// one, or has one in flight, is never reopened: the bridge ends instead (ErrSessionExpired),
// and the harness starts the server again and subscribes anew. One state word (state)
// fences the two: a subscription starts only while no reopen runs, and a reopen starts only
// while no subscription is held or in flight.

// reinitTimeout bounds reopening a session.
const reinitTimeout = 30 * time.Second

var (
	// errReopen: the session could not be reopened under the new credential.
	errReopen = errors.New("could not reopen the session")
	// errSubscribed: the session to reopen holds resource subscriptions (or one is in
	// flight), which a reopened session would lack; the caller ends Serve.
	errSubscribed = errors.New("the session holds resource subscriptions")
	// errRebound: the request belongs to the session of an earlier credential (a DELETE of
	// it, or the resumption of one of its streams), which the new one cannot reach.
	errRebound = errors.New("the session belongs to an earlier credential")
	// errStale: the credential is older than the one the session was opened under, even
	// when asked for again; sending it with that session would mismatch.
	errStale = errors.New("the credential is older than the session's")
	// errPrincipalChanged: the credential acts for another principal than Serve's first.
	errPrincipalChanged = errors.New("the credential acts for another principal")
)

// The fields of the subscription and reopen fence (bridge.state): the count of reopens
// running (reopens of different credentials may overlap), whether the server accepted a
// subscription, and the count of subscriptions in flight.
const (
	stateReopen     uint64 = 1
	stateReopens    uint64 = 1<<16 - 1
	stateSubscribed uint64 = 1 << 16
	stateInFlight   uint64 = 1 << 17
)

// beginSubscribe counts a subscription in flight, unless a reopen runs: then it is false
// and the subscription is not sent (the session it would join is being replaced).
func (b *bridge) beginSubscribe() bool {
	for {
		state := b.state.Load()
		if state&stateReopens != 0 {
			return false
		}

		if b.state.CompareAndSwap(state, state+stateInFlight) {
			return true
		}
	}
}

// endSubscribe ends a subscription in flight; accepted records one the server accepted.
func (b *bridge) endSubscribe(accepted bool) {
	for {
		state := b.state.Load()

		next := state - stateInFlight
		if accepted {
			next |= stateSubscribed
		}

		if b.state.CompareAndSwap(state, next) {
			return
		}
	}
}

// settleSubscribe ends msg's subscription in flight once: before the harness reads its
// answer, which may still be followed by events on its stream, or when its request ends
// unanswered. The harness's next request never finds an answered subscription in flight.
func (b *bridge) settleSubscribe(msg *message) {
	if msg.subscribing {
		msg.subscribing = false
		b.endSubscribe(msg.accepted)
	}
}

// beginReopen counts a reopen running, unless a subscription is held or in flight.
func (b *bridge) beginReopen() bool {
	for {
		state := b.state.Load()
		if b.holds(state) {
			return false
		}

		if b.state.CompareAndSwap(state, state+stateReopen) {
			return true
		}
	}
}

// endReopen ends a reopen running.
func (b *bridge) endReopen() {
	for {
		state := b.state.Load()
		if b.state.CompareAndSwap(state, state-stateReopen) {
			return
		}
	}
}

// holds reports whether state has a subscription held or in flight.
func (*bridge) holds(state uint64) bool {
	return state&stateSubscribed != 0 || state >= stateInFlight
}

// subscribed reports whether a subscription is held or in flight.
func (b *bridge) subscribed() bool { return b.holds(b.state.Load()) }

// boundSession is the session id and the generation of the credential that opened it.
type boundSession struct {
	id  string
	gen uint64
}

// rebind is the reopening of the session under the credential of generation gen; done is
// closed when session and err are set.
type rebind struct {
	err     error
	done    chan struct{}
	session string
	gen     uint64
}

// sessionMode says what a request does with the session of an earlier credential.
type sessionMode int

const (
	// sessionAsIs sends the current session when its credential's (initialize).
	sessionAsIs sessionMode = iota
	// sessionReopen reopens the session first under the request's credential.
	sessionReopen
	// sessionBound sends it only under the credential that opened it, else errRebound.
	sessionBound
)

// bind records session id as opened under generation gen, unless a newer credential's
// session is already recorded.
func (b *bridge) bind(id string, gen uint64) {
	next := &boundSession{id: id, gen: gen}

	for {
		current := b.session.Load()
		if current != nil && current.gen > gen {
			return
		}

		if b.session.CompareAndSwap(current, next) {
			return
		}
	}
}

// sessionFor is the session a request sent with cred carries: only one opened under that
// very credential. It reopens it first (once for every request under cred) when an earlier
// credential opened it; a credential older than the session's is errStale, and a session
// holding a resource subscription (or with one in flight) is errSubscribed.
func (b *bridge) sessionFor(ctx context.Context, cred Credential, mode sessionMode) (string, error) {
	current := b.session.Load()

	switch {
	case current == nil:
		return "", nil
	case cred.Generation == current.gen:
		return current.id, nil
	case mode == sessionAsIs:
		return "", nil
	case cred.Generation < current.gen:
		return "", errStale
	case mode == sessionBound:
		return "", errRebound
	case b.subscribed():
		return "", errSubscribed
	}

	for {
		running := b.rebinding.Load()
		if running != nil && running.gen == cred.Generation {
			select {
			case <-running.done:
				return running.session, running.err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}

		switch current = b.session.Load(); {
		case current.gen == cred.Generation:
			return current.id, nil
		case current.gen > cred.Generation:
			return "", errStale
		}

		next := &rebind{gen: cred.Generation, done: make(chan struct{})}
		if !b.rebinding.CompareAndSwap(running, next) {
			continue
		}

		if b.beginReopen() {
			if next.session, next.err = b.reopen(ctx, cred); next.err == nil {
				b.bind(next.session, cred.Generation)
			}

			b.endReopen()
		} else {
			next.err = errSubscribed
		}

		close(next.done)

		// A failure is not remembered: the next request tries again.
		if next.err != nil {
			b.rebinding.CompareAndSwap(next, nil)
		}

		return next.session, next.err
	}
}

// reopen opens a new session under cred with the harness's initialize request and the
// initialized notification; the answers are the bridge's, not the harness's.
func (b *bridge) reopen(ctx context.Context, cred Credential) (string, error) {
	initialize := b.initialize.Load()
	if initialize == nil {
		return "", errReopen
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reinitTimeout)
	defer cancel()

	resp, err := b.post(ctx, cred, *initialize, "")
	if err != nil {
		return "", errReopen
	}

	session := resp.Header.Get(headerSession)
	refused := renewable(resp)

	drain(resp)

	if err = reopenAnswer(resp.StatusCode, refused); err != nil {
		return "", err
	}

	if session == "" {
		return "", errReopen
	}

	if resp, err = b.post(ctx, cred, []byte(initializedNotification), session); err != nil {
		return "", errReopen
	}

	refused = renewable(resp)

	drain(resp)

	if err = reopenAnswer(resp.StatusCode, refused); err != nil {
		return "", err
	}

	b.logf("hep mcp: reopened the hepos session under the renewed credential")

	return session, nil
}

// errReopenRefused: the server refused the credential a session was reopened under in a way
// a fresh one may not be (renewable), so the request renews it once, as for any request.
var errReopenRefused = fmt.Errorf("%w: the credential was refused", errReopen)

// reopenAnswer is one answer of a reopen, of status (refused: renewable): nil for a success,
// errReopenRefused for a refusal a fresh credential may lift, errReopen otherwise.
func reopenAnswer(status int, refused bool) error {
	switch {
	case status >= 200 && status <= 299:
		return nil
	case refused:
		return errReopenRefused
	default:
		return errReopen
	}
}

// initializedNotification ends a reopened session's initialization.
const initializedNotification = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

// restart answers msg with the restart error, on a context of its own so neither the call's
// nor Serve's cancellation drops it, then ends Serve (ErrSessionExpired): the harness starts
// the server again and subscribes anew.
func (b *bridge) restart(ctx context.Context, msg *message) {
	b.logf("hep mcp: %s: the hepos credential was renewed under resource subscriptions; the MCP server "+
		"must restart", msg.logName())
	b.answer(context.WithoutCancel(ctx), msg, errorLines(msg, codeUpstream, msgResubscribe))
	b.cancel(ErrSessionExpired)
}

// post sends body under cred within session (none: "").
func (b *bridge) post(ctx context.Context, cred Credential, body []byte, session string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.cfg.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", mediaJSON)
	req.Header.Set("Accept", mediaJSON+", "+mediaSSE)
	req.Header.Set("Authorization", "Bearer "+cred.Token)

	if b.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", b.cfg.UserAgent)
	}

	if session != "" {
		setSessionHeaders(req.Header, session, b.negotiated())
	}

	return b.cfg.HTTP.Do(req)
}
