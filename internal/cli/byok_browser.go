package cli

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/pkg/byok"
)

const (
	byokBrowserWait     = 10 * time.Minute
	byokCompleteTimeout = 90 * time.Second
	byokCodexPort       = 1455
	byokCallbackScript  = `history.replaceState(null,"","/done")`
)

var byokCallbackCSP = func() string {
	digest := sha256.Sum256([]byte(byokCallbackScript))

	return "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; script-src 'sha256-" +
		base64.StdEncoding.EncodeToString(digest[:]) + "'"
}()

func (o byokOptions) connect(
	ctx context.Context, env *Env, api *byok.Client, scope byok.Scope, provider, privateDir string,
	reopen func(context.Context) (*byok.Client, error),
) (_ byok.Connection, resultErr error) {
	if env.OpenURL == nil {
		return byok.Connection{}, exit.New(exit.Blocked, "no browser opener is available; connect from a local desktop")
	}

	if err := byokCanConnect(ctx, api, scope, provider); err != nil {
		return byok.Connection{}, err
	}

	port, path := 0, "/callback"
	if provider == "openai" {
		port, path = byokCodexPort, "/auth/callback"
	}

	listeners, endpoint, err := listenByokCallback(ctx, port, path)
	if err != nil {
		return byok.Connection{}, err
	}

	defer func() { resultErr = errors.Join(resultErr, closeByokListeners(listeners)) }()

	auth, err := api.Authorize(ctx, scope, provider, o.connectionName(provider), endpoint.String())
	if err != nil {
		return byok.Connection{}, err
	}

	callback, err := awaitByokCallback(ctx, env, listeners, endpoint, auth, privateDir)
	if err != nil {
		return byok.Connection{}, err
	}

	complete, cancel := context.WithTimeout(ctx, byokCompleteTimeout)
	defer cancel()

	api, err = reopen(complete)
	if err != nil {
		return byok.Connection{}, err
	}

	conn, err := api.Complete(complete, scope, provider, auth, callback)
	if callback.Error != "" {
		return byok.Connection{}, exit.New(exit.Rejected, "provider sign-in was not approved")
	}

	var status *byok.HTTPError
	if errors.As(err, &status) && status.ProviderKeyURL != "" {
		fmt.Fprintln(env.Stderr, "The connection wasn't saved. Delete the unused key at "+status.ProviderKeyURL)
	}

	return conn, err
}

func byokCanConnect(ctx context.Context, api *byok.Client, scope byok.Scope, provider string) error {
	if scope == byok.Workspace {
		options, err := api.Options(ctx)
		if err != nil {
			return err
		}

		for _, option := range options {
			if option.Provider == provider && option.Connect == "oauth" && option.KeyOwner == string(scope) {
				return nil
			}
		}

		return exit.New(
			exit.Blocked,
			"Gateway does not offer workspace browser sign-in for this provider; check set-api-key --workspace",
		)
	}

	subscriptions, err := api.Subscriptions(ctx)
	if err != nil {
		return err
	}

	for _, subscription := range subscriptions {
		if subscription.Provider == provider && subscription.Allowed {
			return nil
		}
	}

	return exit.New(exit.Blocked, "Gateway does not offer personal browser sign-in for this provider in this workspace")
}

func listenByokCallback(ctx context.Context, port int, path string) ([]net.Listener, *url.URL, error) {
	config := net.ListenConfig{}

	v4, err := config.Listen(ctx, "tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, nil, exit.New(
			exit.Blocked,
			"could not open the local provider callback; close any other sign-in and try again",
		)
	}

	_, chosen, err := net.SplitHostPort(v4.Addr().String())
	if err != nil {
		return nil, nil, errors.Join(
			exit.New(exit.Failure, "could not identify the local provider callback port"),
			v4.Close(),
		)
	}

	listeners := []net.Listener{v4}

	v6, err := config.Listen(ctx, "tcp6", net.JoinHostPort("::1", chosen))
	if err == nil {
		listeners = append(listeners, v6)
	} else if !errors.Is(err, syscall.EAFNOSUPPORT) && !errors.Is(err, syscall.EADDRNOTAVAIL) {
		return nil, nil, errors.Join(
			exit.New(exit.Blocked, "could not open the local provider callback on IPv6"),
			v4.Close(),
		)
	}

	return listeners, &url.URL{Scheme: "http", Host: net.JoinHostPort("localhost", chosen), Path: path}, nil
}

func closeByokListeners(listeners []net.Listener) error {
	var closeErr error

	for _, listener := range listeners {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			closeErr = errors.Join(closeErr, err)
		}
	}

	return closeErr
}

type byokBrowserResult struct {
	callback byok.Callback
	err      error
}

func awaitByokCallback(
	ctx context.Context,
	env *Env,
	listeners []net.Listener,
	endpoint *url.URL,
	auth byok.Authorization,
	privateDir string,
) (_ byok.Callback, resultErr error) {
	deadline := time.Now().Add(byokBrowserWait)
	if !auth.ExpiresAt.IsZero() && auth.ExpiresAt.Before(deadline) {
		deadline = auth.ExpiresAt
	}

	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	results := make(chan byokBrowserResult, 1)
	failures := make(chan struct{}, len(listeners))
	server := &http.Server{
		Handler:           byokCallbackHandler(endpoint, auth.State, results),
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second,
	}

	defer func() { resultErr = errors.Join(resultErr, server.Close()) }()

	for _, listener := range listeners {
		go func() {
			if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				failures <- struct{}{}
			}
		}()
	}

	handoff, clean, err := byokBrowserHandoff(privateDir, auth.URL)
	if err != nil {
		return byok.Callback{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, clean()) }()

	if err := env.OpenURL(wait, handoff); err != nil {
		return byok.Callback{}, exit.New(exit.Blocked, "could not open the browser for provider sign-in")
	}

	fmt.Fprintln(env.Stderr, "Finish provider sign-in in the browser. Press Ctrl-C to cancel.")

	select {
	case result := <-results:
		return result.callback, result.err
	case <-failures:
		return byok.Callback{}, exit.New(exit.Failure, "the local provider callback listener stopped")
	case <-wait.Done():
		if ctx.Err() != nil {
			return byok.Callback{}, ctx.Err()
		}

		return byok.Callback{}, exit.New(
			exit.Blocked,
			"provider sign-in expired before the browser returned; run connect again",
		)
	}
}

// Launchers pass their URL on argv. Other local users must not see the OAuth
// state there, so the browser starts at a file only this account can read.
func byokBrowserHandoff(privateDir, consentURL string) (string, func() error, error) {
	if !filepath.IsAbs(privateDir) {
		return "", nil, exit.New(exit.Blocked, "no private browser handoff directory is available")
	}

	dir, err := os.MkdirTemp(privateDir, "byok-")
	if err != nil {
		return "", nil, exit.New(exit.Blocked, "could not create a private browser handoff")
	}

	path := filepath.Join(dir, "connect.html")
	clean := func() error {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}

		return errors.Join(err, os.Remove(dir))
	}
	target := html.EscapeString(consentURL)
	page := "<!doctype html><meta charset=utf-8><title>Open provider sign-in</title>" +
		`<meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=` + target + `">` +
		`<a rel="noreferrer" href="` + target + `">Continue to provider sign-in</a>`

	if err = credentials.WritePrivateFile(path, []byte(page)); err != nil {
		return "", nil, errors.Join(exit.New(exit.Blocked, "could not write the private browser handoff"), clean())
	}

	return (&url.URL{Scheme: "file", Path: path}).String(), clean, nil
}

func byokCallbackHandler(endpoint *url.URL, state string, results chan<- byokBrowserResult) http.Handler {
	var used atomic.Bool

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", byokCallbackCSP)

		if r.Method != http.MethodGet || r.Host != endpoint.Host || r.URL.Path != endpoint.Path {
			http.NotFound(w, r)

			return
		}

		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(query["state"]) != 1 || state == "" ||
			subtle.ConstantTimeCompare([]byte(state), []byte(query.Get("state"))) != 1 ||
			len(query["error"]) > 1 || len(query["code"]) > 1 {
			http.Error(w, "Invalid sign-in callback.", http.StatusBadRequest)

			return
		}

		result := byok.Callback{Code: query.Get("code"), State: state, Error: query.Get("error")}
		if (result.Code == "") == (result.Error == "") || !used.CompareAndSwap(false, true) {
			http.Error(w, "Invalid or already used sign-in callback.", http.StatusBadRequest)

			return
		}

		if result.Error != "" {
			result.Error = "access_denied"
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")

		if err := writeByokCallback(w); err != nil {
			results <- byokBrowserResult{err: exit.New(exit.Failure, "could not confirm the callback in the browser")}

			return
		}

		results <- byokBrowserResult{callback: result}
	})
}

func writeByokCallback(w http.ResponseWriter) error {
	if _, err := io.WriteString(w, "<!doctype html><title>hepos provider sign-in</title><script>"+byokCallbackScript+
		"</script><h1>Return to hep</h1><p>The terminal will tell you whether the connection succeeded.</p>"); err != nil {
		return err
	}

	return http.NewResponseController(w).Flush()
}
