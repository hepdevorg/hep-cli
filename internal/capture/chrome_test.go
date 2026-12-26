package capture_test

import (
	"bytes"
	"context"
	"errors"
	"image/png"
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

	"github.com/hepdevorg/hep-cli/internal/capture"
	"github.com/hepdevorg/hep-cli/internal/config"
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

	chrome, err := capture.Launch(context.Background(), path, capture.ChromeEnv(config.FromEnviron().Get))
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
		// Chrome 158 also asks for /favicon.ico, without the theme.
		if r.URL.Path == "/" {
			got := r.URL.Query().Get("theme")
			theme.Store(&got)
		}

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

		img, err := png.Decode(bytes.NewReader(shot.PNG))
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

// TestChromeShootsAPageWithATextField: Chrome asks its autofill server about
// a page's text fields, which must not count as a request of the page
// (hep-cli#169).
func TestChromeShootsAPageWithATextField(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		html(t, w, `document.body.insertAdjacentHTML("beforeend", '<input name="q" aria-label="Search">');`)
	})

	for _, viewport := range capture.Viewports {
		if _, err := chrome.Shoot(t.Context(), target, viewport, "light"); err != nil {
			t.Errorf("%v: %v", viewport, err)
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

// remoteHost is a server on 127.0.0.2: reachable on this machine, but not a
// loopback host a capture may load, so it stands for any remote server.
func remoteHost(t *testing.T, hits *atomic.Int64) string {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip("no 127.0.0.2 on this machine:", err)
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server.URL
}

// TestChromeConfinesEveryTarget: frames of another loopback origin, workers,
// popups and WebRTC reach nothing remote, and a redirect inside a frame of
// another origin still fails the capture.
func TestChromeConfinesEveryTarget(t *testing.T) {
	t.Parallel()

	chrome := launch(t)

	var remoteHits, workerHits atomic.Int64

	remote := remoteHost(t, &remoteHits)

	var other *url.URL

	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/frame-redirect":
			html(t, w, `const f = document.createElement("iframe"); f.src = "`+other.String()+`frame"; `+
				`document.body.appendChild(f);`)
		case "/escape":
			html(t, w, `const f = document.createElement("iframe"); f.src = "`+other.String()+`remote"; `+
				`document.body.appendChild(f); try { new Worker("/worker.js"); } catch (e) {} `+
				`window.open("`+remote+`/popup"); `+
				`try { new RTCPeerConnection({iceServers: [{urls: "stun:127.0.0.2:3478"}]}); } catch (e) {}`)
		case "/worker.js":
			workerHits.Add(1)
		default:
			html(t, w, "")
		}
	})

	other = serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/frame":
			html(t, w, `fetch("/redirect");`)
		case "/redirect":
			http.Redirect(w, r, "/", http.StatusFound)
		case "/remote":
			html(t, w, `fetch("`+remote+`/frame").catch(() => {});`)
		default:
			html(t, w, "")
		}
	})
	// The frame is another site: localhost, where the page is 127.0.0.1.
	other.Host = "localhost:" + other.Port()
	other.Path = "/"

	u := *target
	u.Path = "/frame-redirect"

	if _, err := chrome.Shoot(t.Context(), &u, capture.Viewports[0], "light"); !errors.Is(err, capture.ErrRefused) ||
		!strings.Contains(err.Error(), "redirect") {
		t.Errorf("a redirect in a frame of another origin: %v; want a refusal", err)
	}

	u.Path = "/escape"
	if _, err := chrome.Shoot(t.Context(), &u, capture.Viewports[0], "light"); err != nil {
		t.Log("the escaping page:", err)
	}

	if remoteHits.Load() != 0 || workerHits.Load() != 0 {
		t.Errorf("the remote server had %d requests and the worker script %d; want none", remoteHits.Load(),
			workerHits.Load())
	}
}

// TestChromeRefusesANavigationAway: a page that replaces itself during the
// wait is not captured as the target.
func TestChromeRefusesANavigationAway(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			html(t, w, `setTimeout(() => { location.href = "/elsewhere"; }, 50);`)

			return
		}

		html(t, w, "")
	})

	if _, err := chrome.Shoot(
		t.Context(),
		target,
		capture.Viewports[0],
		"light",
	); !errors.Is(
		err,
		capture.ErrRefused,
	) ||
		!strings.Contains(err.Error(), "navigated away") {
		t.Errorf("a page that navigates away: %v; want a refusal", err)
	}
}

// TestChromeFinishesAnimations: a finite animation is captured at its end,
// whatever the time it started.
func TestChromeFinishesAnimations(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")

		_, err := io.WriteString(w, `<!doctype html><style>@keyframes go { from { background: rgb(255, 0, 0); } `+
			`to { background: rgb(0, 0, 255); } } body { margin: 0; animation: go 60s forwards; }`+
			`@media (prefers-reduced-motion: reduce) { body { animation-duration: 60s; } }</style><body></body>`)
		if err != nil {
			t.Error(err)
		}
	})

	shot, err := chrome.Shoot(t.Context(), target, capture.Viewports[1], "light")
	if err != nil {
		t.Fatal(err)
	}

	img, err := png.Decode(bytes.NewReader(shot.PNG))
	if err != nil {
		t.Fatal(err)
	}

	if r, _, b, _ := img.At(10, 10).RGBA(); r != 0 || b != 0xffff {
		t.Errorf("pixel r=%#x b=%#x; want the animation's end (blue)", r, b)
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

// TestChromeRefusesANavigationAtLoad: a page that replaces itself as soon as
// it loads is not captured as the target.
func TestChromeRefusesANavigationAtLoad(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			html(t, w, `addEventListener("load", () => location.replace("/elsewhere"));`)

			return
		}

		html(t, w, "")
	})

	for range 5 {
		_, err := chrome.Shoot(t.Context(), target, capture.Viewports[0], "light")
		if !errors.Is(err, capture.ErrRefused) || !strings.Contains(err.Error(), "navigated away") {
			t.Fatalf("a page that navigates at load: %v; want a refusal", err)
		}
	}
}

// TestChromeFinishesAnimationsInFrames: a frame's finite animation, of
// another loopback origin, is captured at its end too.
func TestChromeFinishesAnimationsInFrames(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	frame := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")

		_, err := io.WriteString(w, `<!doctype html><style>@keyframes go { from { background: rgb(255, 0, 0); } `+
			`to { background: rgb(0, 0, 255); } } body { margin: 0; animation: go 60s forwards; }</style><body>`)
		if err != nil {
			t.Error(err)
		}
	})
	frame.Host = "localhost:" + frame.Port()

	target := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")

		_, err := io.WriteString(w, `<!doctype html><style>body { margin: 0; } iframe { border: 0; width: 390px; `+
			`height: 844px; }</style><iframe src="`+frame.String()+`/"></iframe>`)
		if err != nil {
			t.Error(err)
		}
	})

	shot, err := chrome.Shoot(t.Context(), target, capture.Viewports[1], "light")
	if err != nil {
		t.Fatal(err)
	}

	img, err := png.Decode(bytes.NewReader(shot.PNG))
	if err != nil {
		t.Fatal(err)
	}

	if r, _, b, _ := img.At(100, 100).RGBA(); r != 0 || b != 0xffff {
		t.Errorf("frame pixel r=%#x b=%#x; want the animation's end (blue)", r, b)
	}
}

// TestChromeRefusesAFrameItCannotFreeze: a document without a root element
// cannot have its animations finished, so it is refused, not captured as is.
func TestChromeRefusesAFrameItCannotFreeze(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		html(t, w, `document.documentElement.remove();`)
	})

	_, err := chrome.Shoot(t.Context(), target, capture.Viewports[0], "light")
	if !errors.Is(err, capture.ErrRefused) || !strings.Contains(err.Error(), "no HTML document") {
		t.Fatalf("a page without a root element: %v; want a refusal", err)
	}
}

// TestChromeRefusesAnSVGFrame: an SVG document has a root but its SMIL
// animations run on their own timeline, which a capture cannot finish.
func TestChromeRefusesAnSVGFrame(t *testing.T) {
	t.Parallel()

	chrome := launch(t)
	target := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/a.svg" {
			w.Header().Set("Content-Type", "image/svg+xml")

			_, err := io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10">`+
				`<rect width="10" height="10"><animate attributeName="x" from="0" to="5" dur="60s"/></rect></svg>`)
			if err != nil {
				t.Error(err)
			}

			return
		}

		html(t, w, `document.body.insertAdjacentHTML("beforeend", '<iframe src="/a.svg"></iframe>');`)
	})

	_, err := chrome.Shoot(t.Context(), target, capture.Viewports[0], "light")
	if !errors.Is(err, capture.ErrRefused) || !strings.Contains(err.Error(), "no HTML document") {
		t.Fatalf("a page with an SVG frame: %v; want a refusal", err)
	}
}
