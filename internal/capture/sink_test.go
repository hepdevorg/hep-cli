package capture

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// TestChromeSendsEveryRemoteRequestToHepsSink: a tab hep does not intercept
// (as a worker's or a popup's) still reaches no remote server: Chrome hands
// the request to hep's own refusing proxy.
func TestChromeSendsEveryRemoteRequestToHepsSink(t *testing.T) {
	t.Parallel()

	path, err := FindChrome("", exec.LookPath)
	if err != nil {
		t.Skip("no Chrome on this machine:", err)
	}

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip("no 127.0.0.2 on this machine:", err)
	}

	var hits atomic.Int64

	remote := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	remote.Listener = listener
	remote.Start()
	t.Cleanup(remote.Close)

	chrome, err := Launch(context.Background(), path, ChromeEnv(config.FromEnviron().Get))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := chrome.Close(); err != nil {
			t.Error(err)
		}
	})

	tab, cancel := chromedp.NewContext(chrome.ctx)
	defer cancel()

	ctx, stop := context.WithTimeout(tab, 20*time.Second)
	defer stop()

	_ = chromedp.Do(ctx, chromedp.Navigate(remote.URL+"/plain")) //nolint:errcheck // the load fails by design.

	if hits.Load() != 0 {
		t.Errorf("the remote server had %d requests from a tab hep does not intercept", hits.Load())
	}

	if chrome.sink.connections.Load() == 0 {
		t.Error("the request did not reach hep's refusing proxy")
	}
}

// TestChromeRefusesACaptureTheSinkSawTrafficDuring: a request that reaches
// hep's refusing proxy while a page loads (one the tab does not see) refuses
// the capture rather than taking it without that request.
func TestChromeRefusesACaptureTheSinkSawTrafficDuring(t *testing.T) {
	t.Parallel()

	path, err := FindChrome("", exec.LookPath)
	if err != nil {
		t.Skip("no Chrome on this machine:", err)
	}

	chrome, err := Launch(context.Background(), path, ChromeEnv(config.FromEnviron().Get))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := chrome.Close(); err != nil {
			t.Error(err)
		}
	})

	var leak atomic.Bool

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if leak.Load() {
			conn, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", chrome.sink.listener.Addr().String())
			if err == nil {
				_, _ = io.ReadAll(conn) //nolint:errcheck // the sink closes it unanswered.
				_ = conn.Close()        //nolint:errcheck // closed by the sink.
			}
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><p>ok</p>") //nolint:errcheck // the test reads the outcome.
	}))
	t.Cleanup(target.Close)

	u, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = chrome.Shoot(t.Context(), u, Viewports[0], "light"); err != nil {
		t.Fatalf("a page with no traffic off loopback: %v", err)
	}

	leak.Store(true)

	if _, err = chrome.Shoot(t.Context(), u, Viewports[0], "light"); !errors.Is(err, ErrRefused) ||
		!strings.Contains(err.Error(), "off loopback") {
		t.Fatalf("a capture the sink saw traffic during: %v; want a refusal", err)
	}
}
