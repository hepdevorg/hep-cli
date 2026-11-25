package capture_test

import (
	"bytes"
	"context"
	"errors"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/capture"
)

// page answers a page whose background follows the theme query parameter
// and prefers-color-scheme, and whose body runs script.
const page = `<!doctype html><html><head><style>
body { margin: 0; background: rgb(255, 255, 255); }
@media (prefers-color-scheme: dark) { body { background: rgb(0, 0, 0); } }
</style></head><body><p id="out">ok</p><script>%s</script></body></html>`

func launch(t *testing.T) *capture.Chrome {
	t.Helper()

	path, err := capture.FindChrome("", exec.LookPath)
	if err != nil {
		t.Skip("no Chrome on this machine:", err)
	}

	chrome, err := capture.Launch(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := chrome.Close(); err != nil {
			t.Error(err)
		}
	})

	return chrome
}

func serve(t *testing.T, handler http.HandlerFunc) *url.URL {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	return u
}

func html(t *testing.T, w http.ResponseWriter, script string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	if _, err := io.WriteString(w, strings.Replace(page, "%s", script, 1)); err != nil {
		t.Error(err)
	}
}

func TestChromeShootsAViewportInATheme(t *testing.T) {
	t.Parallel()

	chrome := launch(t)

	if !strings.HasPrefix(chrome.Product(), "chrome/") {
		t.Errorf("product %q; want chrome/<version>", chrome.Product())
	}

	var theme atomic.Pointer[string]

	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		got := r.URL.Query().Get("theme")
		theme.Store(&got)
		html(t, w, "")
	})

	for _, tc := range []struct {
		theme string
		pixel uint32
	}{{"light", 0xffff}, {"dark", 0}} {
		shot, err := chrome.Shoot(t.Context(), target, capture.Viewports[1], tc.theme)
		if err != nil {
			t.Fatalf("%s: %v", tc.theme, err)
		}

		img, err := png.Decode(bytes.NewReader(shot))
		if err != nil {
			t.Fatal(err)
		}

		if size := img.Bounds().Size(); size.X != 390 || size.Y != 844 {
			t.Errorf("%s: screenshot %v; want 390x844", tc.theme, size)
		}

		if r, _, _, _ := img.At(380, 830).RGBA(); r != tc.pixel {
			t.Errorf("%s: background red %#x; want %#x", tc.theme, r, tc.pixel)
		}

		if got := theme.Load(); got == nil || *got != tc.theme {
			t.Errorf("loaded with theme %v; want %q", got, tc.theme)
		}
	}
}

func TestChromeRefusesWhatTheRulesRefuse(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	sockets := make(chan string, 4)

	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/remote":
			html(t, w, `const i = new Image(); i.src = "http://127.0.0.2:9/pixel.png"; document.body.appendChild(i);`)
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/sub-redirect":
			html(t, w, `fetch("/redirect");`)
		case "/missing":
			http.NotFound(w, r)
		case "/socket":
			html(t, w, `try { new WebSocket("ws://" + location.host + "/ws"); } catch (e) {} `+
				`fetch("/report?ws=" + (typeof WebSocket === "function" ? "fn" : "none"));`)
		case "/report":
			sockets <- r.URL.RawQuery
		case "/ws":
			sockets <- "connected"
		default:
			html(t, w, "")
		}
	})

	for path, want := range map[string]string{
		"/remote": "remote request", "/redirect": "redirect", "/sub-redirect": "redirect", "/missing": "HTTP 404",
	} {
		u := *target
		u.Path = path

		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)

		_, err := chrome.Shoot(ctx, &u, capture.Viewports[0], "light")
		if !errors.Is(err, capture.ErrRefused) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want a refusal naming %q", path, err, want)
		}

		cancel()
	}

	u := *target
	u.Path = "/socket"

	if _, err := chrome.Shoot(t.Context(), &u, capture.Viewports[0], "light"); err != nil {
		t.Fatal(err)
	}

	for len(sockets) > 0 {
		if got := <-sockets; got == "connected" {
			t.Error("a WebSocket reached the server")
		}
	}

	remote, err := url.Parse("http://192.0.2.1/")
	if err != nil {
		t.Fatal(err)
	}

	if _, err = chrome.Shoot(t.Context(), remote, capture.Viewports[0], "light"); !errors.Is(err, capture.ErrRefused) {
		t.Errorf("a remote page: %v; want a refusal", err)
	}
}

func TestLoopback(t *testing.T) {
	t.Parallel()

	for raw, want := range map[string]bool{
		"http://127.0.0.1:4317/": true, "https://localhost/x": true, "http://[::1]:8080/": true,
		"http://LOCALHOST/": true, "http://user:pw@127.0.0.1/": false, "ftp://127.0.0.1/": false,
		"http://127.0.0.2/": false, "http://example.com/": false, "http://localhost.example.com/": false,
		"file:///etc/passwd": false, "http://0.0.0.0/": false,
	} {
		if got := capture.LoopbackString(raw); got != want {
			t.Errorf("Loopback(%q) = %v; want %v", raw, got, want)
		}
	}
}
