package capture

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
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
