package mcpbridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/bytedance/sonic"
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
	// errStale: the credential is older than the one the session was opened under, even
	// when asked for again; sending it with that session would mismatch.
	errStale = errors.New("the credential is older than the session's")
	// errPrincipalChanged: the credential acts for another principal than Serve's first.
	errPrincipalChanged = errors.New("the credential acts for another principal")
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
// credential opened it; a credential older than the session's is errStale.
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

		var applied map[string]bool

		next.session, applied, next.err = b.reopen(ctx, cred)
		if next.err == nil {
			b.bind(next.session, cred.Generation)
			// A subscription changed between the reopen's last look and the bind
			// reached only the old session (track saw it current): carry it.
			b.settle(ctx, cred, next.session, applied)
		}

		close(next.done)

		// A failure is not remembered: the next request tries again.
		if next.err != nil {
			b.rebinding.CompareAndSwap(next, nil)
		}

		return next.session, next.err
	}
}

// reopen opens a new session under cred with the harness's initialize request, the
// initialized notification and the harness's resource subscriptions; the answers are the
// bridge's, not the harness's. applied are the subscriptions the new session holds.
func (b *bridge) reopen(ctx context.Context, cred Credential) (string, map[string]bool, error) {
	initialize := b.initialize.Load()
	if initialize == nil {
		return "", nil, errReopen
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reinitTimeout)
	defer cancel()

	resp, err := b.post(ctx, cred, *initialize, "")
	if err != nil {
		return "", nil, errReopen
	}

	session := resp.Header.Get(headerSession)

	drain(resp)

	if resp.StatusCode < 200 || resp.StatusCode > 299 || session == "" {
		return "", nil, errReopen
	}

	if resp, err = b.post(ctx, cred, []byte(initializedNotification), session); err != nil {
		return "", nil, errReopen
	}

	drain(resp)

	applied := map[string]bool{}
	if resp.StatusCode < 200 || resp.StatusCode > 299 || !b.reconcile(ctx, cred, session, applied) {
		return "", nil, errReopen
	}

	b.logf("hep mcp: reopened the hepos session under the renewed credential")

	return session, applied, nil
}

// settle reconciles a just bound session's subscriptions once more, best effort.
func (b *bridge) settle(ctx context.Context, cred Credential, session string, applied map[string]bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reinitTimeout)
	defer cancel()

	if !b.reconcile(ctx, cred, session, applied) {
		b.logf("hep mcp: could not carry a resource subscription into the reopened hepos session")
	}
}

// initializedNotification ends a reopened session's initialization.
const initializedNotification = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

// reconcileRounds bounds how often a reopen looks again at subscriptions changing under it.
const reconcileRounds = 4

// track records a resource subscription change the server accepted, which a reopened
// session must carry. A change made in a session that was replaced meanwhile is carried
// into the current one at once; one made while a reopen runs makes it look again.
func (b *bridge) track(ctx context.Context, msg *message) {
	switch msg.method {
	case "resources/subscribe":
		b.subscriptions.Store(msg.uri, bytes.Clone(msg.raw))
	case "resources/unsubscribe":
		b.subscriptions.Delete(msg.uri)
	default:
		return
	}

	b.subscriptionsChanged.Add(1)

	current := b.session.Load()
	if current == nil || current.id == msg.session {
		return
	}

	// Under a credential of another generation the session is about to be reopened, and
	// that reopen carries every subscription.
	cred, err := b.credential(ctx, 0)
	if err != nil || cred.Generation != current.gen {
		return
	}

	if !b.postAccepted(ctx, cred, msg.raw, msg.id, current.id) {
		b.logf("hep mcp: %s: could not carry it into the reopened hepos session", msg.logName())
	}
}

// reconcile makes session hold the harness's subscriptions: it subscribes what applied
// lacks and unsubscribes what the harness dropped, until no change came in meanwhile. It
// reports whether the server accepted every change.
func (b *bridge) reconcile(ctx context.Context, cred Credential, session string, applied map[string]bool) bool {
	for range reconcileRounds {
		seen := b.subscriptionsChanged.Load()
		wanted := map[string][]byte{}

		b.subscriptions.Range(func(uri string, raw []byte) bool {
			wanted[uri] = raw

			return true
		})

		for uri, raw := range wanted {
			if !applied[uri] {
				if !b.postAccepted(ctx, cred, raw, parseMessage(raw).id, session) {
					return false
				}

				applied[uri] = true
			}
		}

		for uri := range applied {
			if _, still := wanted[uri]; still {
				continue
			}

			body, id, err := b.unsubscribeRequest(uri)
			if err != nil || !b.postAccepted(ctx, cred, body, id, session) {
				return false
			}

			delete(applied, uri)
		}

		if b.subscriptionsChanged.Load() == seen {
			return true
		}
	}

	return false
}

// unsubscribeRequest is a bridge-made resources/unsubscribe for uri, with an id of its own.
func (b *bridge) unsubscribeRequest(uri string) ([]byte, json.RawMessage, error) {
	id, err := sonic.Marshal("hep-reconcile-" + strconv.FormatUint(b.requestIDs.Add(1), 10))
	if err != nil {
		return nil, nil, err
	}

	body, err := sonic.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": json.RawMessage(id), "method": "resources/unsubscribe",
		"params": map[string]string{"uri": uri},
	})

	return body, id, err
}

// postAccepted sends request body (with id) within session and reports whether the server
// answered it with a result, in a JSON body or on its event stream.
func (b *bridge) postAccepted(ctx context.Context, cred Credential, body []byte, id json.RawMessage,
	session string,
) bool {
	resp, err := b.post(ctx, cred, body, session)
	if err != nil {
		return false
	}

	defer drain(resp)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return false
	}

	switch mediaType(resp) {
	case mediaJSON:
		data, release, err := readBody(resp.Body, b.mem)
		defer release()

		_, ok := result(data, id)

		return err == nil && ok
	case mediaSSE:
		state := streamState{mem: b.mem}
		defer state.release()

		events := newSSEReader(resp.Body, &state)
		defer events.close()

		for {
			data, err := events.next()
			if err != nil {
				return false
			}

			if answered, ok := result(data, id); answered {
				return ok
			}
		}
	}

	return false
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
