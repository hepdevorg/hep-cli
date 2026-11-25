package mcpbridge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"time"
)

// A session (protocols before 2026-07-28) belongs to the credential that opened it: hepos
// binds it to the bearer, and answers a request carrying it under another bearer with a
// JSON-RPC error. A new credential is therefore a reconnect boundary: before the first
// request under it, the bridge opens a new session with the harness's own initialize
// request and the initialized notification, and every later request carries that session.
// A session holding resource subscriptions is not reopened: the bridge ends instead, and
// the harness starts the server again and subscribes anew.

// reinitTimeout bounds reopening a session.
const reinitTimeout = 30 * time.Second

var (
	// errReopen: the session could not be reopened under the new credential.
	errReopen = errors.New("could not reopen the session")
	// errSubscribed: the session to reopen holds resource subscriptions, which a reopened
	// session would lack; the caller ends Serve (ErrSessionExpired).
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

// boundSession is the session id and the generation of the credential that opened it. A
// provisional one is a reopened session published before the bridge decided it may use it
// (no resource subscription came in meanwhile): no request carries it.
type boundSession struct {
	id          string
	gen         uint64
	provisional bool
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
// session is already recorded, and returns what it recorded (nil when it did not).
func (b *bridge) bind(id string, gen uint64, provisional bool) *boundSession {
	next := &boundSession{id: id, gen: gen, provisional: provisional}

	for {
		current := b.session.Load()
		if current != nil && current.gen > gen {
			return nil
		}

		if b.session.CompareAndSwap(current, next) {
			return next
		}
	}
}

// sessionFor is the session a request sent with cred carries: only one opened under that
// very credential. It reopens it first (once for every request under cred) when an earlier
// credential opened it; a credential older than the session's is errStale, and a session
// holding resource subscriptions is errSubscribed.
func (b *bridge) sessionFor(ctx context.Context, cred Credential, mode sessionMode) (string, error) {
	current := b.session.Load()

	switch {
	case current == nil:
		return "", nil
	case cred.Generation == current.gen && !current.provisional:
		return current.id, nil
	case mode == sessionAsIs:
		return "", nil
	case cred.Generation < current.gen:
		return "", errStale
	case mode == sessionBound:
		return "", errRebound
	case cred.Generation > current.gen && b.subscriptions.Size() > 0:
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
		case current.gen == cred.Generation && current.provisional:
			// A reopened session the bridge decided not to use.
			return "", errSubscribed
		case current.gen == cred.Generation:
			return current.id, nil
		case current.gen > cred.Generation:
			return "", errStale
		}

		next := &rebind{gen: cred.Generation, done: make(chan struct{})}
		if !b.rebinding.CompareAndSwap(running, next) {
			continue
		}

		next.session, next.err = b.reopen(ctx, cred)
		if next.err == nil {
			next.err = b.publish(next.session, cred.Generation)
		}

		close(next.done)

		// A failure is not remembered: the next request tries again.
		if next.err != nil {
			b.rebinding.CompareAndSwap(next, nil)
		}

		return next.session, next.err
	}
}

// publish makes the reopened session id of generation gen the one requests carry, unless
// a resource subscription came in meanwhile, which it lacks (errSubscribed). The session is
// published provisionally first, so a subscription the old session accepts later sees it
// replaced (track); only then are subscriptions looked at, and only without one does the
// session become usable.
func (b *bridge) publish(id string, gen uint64) error {
	provisional := b.bind(id, gen, true)
	if provisional == nil {
		return errStale
	}

	if b.subscriptions.Size() > 0 {
		return errSubscribed
	}

	if !b.session.CompareAndSwap(provisional, &boundSession{id: id, gen: gen}) {
		return errStale
	}

	return nil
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

	drain(resp)

	if resp.StatusCode < 200 || resp.StatusCode > 299 || session == "" {
		return "", errReopen
	}

	if resp, err = b.post(ctx, cred, []byte(initializedNotification), session); err != nil {
		return "", errReopen
	}

	drain(resp)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", errReopen
	}

	b.logf("hep mcp: reopened the hepos session under the renewed credential")

	return session, nil
}

// initializedNotification ends a reopened session's initialization.
const initializedNotification = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

// track records a resource subscription change the server accepted. It reports whether a
// subscription was accepted by a session already replaced: the replacement lacks it, so the
// caller answers the request with the restart error and ends Serve (ErrSessionExpired);
// the harness then starts the server again and subscribes anew.
func (b *bridge) track(msg *message) (replaced bool) {
	switch msg.method {
	case "resources/subscribe":
		b.subscriptions.Store(msg.uri, struct{}{})
	case "resources/unsubscribe":
		b.subscriptions.Delete(msg.uri)

		return false
	default:
		return false
	}

	current := b.session.Load()

	return current != nil && current.id != msg.session
}

// answerReplaced answers a subscription a replaced session accepted with the restart
// error, then ends Serve.
func (b *bridge) answerReplaced(ctx context.Context, msg *message) {
	b.logf("hep mcp: %s: accepted by a hepos session already replaced; the MCP server must restart",
		msg.logName())
	b.answer(ctx, msg, errorLines(msg, codeUpstream, msgResubscribe))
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
