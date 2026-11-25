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

// reinitTimeout bounds reopening a session.
const reinitTimeout = 30 * time.Second

var (
	// errReopen: the session could not be reopened under the new credential.
	errReopen = errors.New("could not reopen the session")
	// errRebound: the request belongs to the session of an earlier credential (a DELETE of
	// it, or the resumption of one of its streams), which the new one cannot reach.
	errRebound = errors.New("the session belongs to an earlier credential")
)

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
	// sessionAsIs sends the current session whatever opened it (initialize).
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

// sessionFor is the session a request sent with cred carries, reopening it first (once
// for every request under cred) when an earlier credential opened it.
func (b *bridge) sessionFor(ctx context.Context, cred Credential, mode sessionMode) (string, error) {
	current := b.session.Load()

	switch {
	case current == nil:
		return "", nil
	case mode == sessionAsIs || cred.Generation <= current.gen:
		return current.id, nil
	case mode == sessionBound:
		return "", errRebound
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

		if current = b.session.Load(); current.gen >= cred.Generation {
			return current.id, nil
		}

		next := &rebind{gen: cred.Generation, done: make(chan struct{})}
		if !b.rebinding.CompareAndSwap(running, next) {
			continue
		}

		next.session, next.err = b.reopen(ctx, cred)
		if next.err == nil {
			b.bind(next.session, cred.Generation)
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
