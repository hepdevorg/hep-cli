package capture

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
)

// MinChromeMajor is the oldest Chrome hep starts: the first whose plain
// --headless is the unified headless mode. hep is tested with Chrome 153.
const MinChromeMajor = 132

const (
	// loadTimeout bounds one page load, as the studio's goto.
	loadTimeout = 30 * time.Second
	// idleFor is how long the page makes no request before it counts as
	// settled (Playwright's networkidle).
	idleFor = 500 * time.Millisecond
	// settle is the pause after the two frames, as the studio's.
	settle = 200 * time.Millisecond
	// poll is how often the network idle wait looks.
	poll = 25 * time.Millisecond
)

// ErrNoChrome is a machine without a Chrome hep can run.
var ErrNoChrome = errors.New("no usable Chrome or Chromium")

// chromeNames are the executables hep looks for on the PATH, then the
// platform's usual install paths.
func chromeNames(goos string) []string {
	switch goos {
	case "darwin":
		return []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"google-chrome", "chromium",
		}
	case "windows":
		return []string{
			"chrome", "chrome.exe",
			`C:\Program Files\Google\Chrome\Application\chrome.exe`,
			`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		}
	default:
		return []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"}
	}
}

// FindChrome is explicit when set (HEP_CHROME), else the first Chrome or
// Chromium lookPath finds.
func FindChrome(explicit string, lookPath func(string) (string, error)) (string, error) {
	if explicit != "" {
		path, err := lookPath(explicit)
		if err != nil {
			return "", fmt.Errorf("%w: HEP_CHROME does not name an executable", ErrNoChrome)
		}

		return path, nil
	}

	for _, name := range chromeNames(runtime.GOOS) {
		if path, err := lookPath(name); err == nil {
			return path, nil
		}
	}

	return "", fmt.Errorf("%w: install Chrome %d or later, or set HEP_CHROME to its executable", ErrNoChrome,
		MinChromeMajor)
}

// Chrome is a headless Chrome that renders captures.
type Chrome struct {
	ctx     context.Context
	cancel  []context.CancelFunc
	sink    *sink
	product string
}

// sink is the proxy Chrome sends every request that is not to a loopback
// host: hep's own listener, which closes each connection unanswered, so such
// a request fails in every target of the browser (pages, frames, workers,
// popups), not only where hep intercepts.
type sink struct {
	listener net.Listener
	// connections counts the requests it refused.
	connections atomic.Int64
}

func newSink(ctx context.Context) (*sink, error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	s := &sink{listener: listener}

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}

			s.connections.Add(1)

			_ = conn.Close() //nolint:errcheck // refusing: nothing to report.
		}
	}()

	return s, nil
}

// browserFlags confine the whole browser, beyond the tab hep intercepts.
func browserFlags(proxy string) []chromedp.ExecAllocatorOption {
	return []chromedp.ExecAllocatorOption{
		chromedp.Flag("headless", true),
		chromedp.Flag("hide-scrollbars", true),
		chromedp.Flag("mute-audio", true),
		chromedp.Flag("force-device-scale-factor", "1"),
		// Only exactly these loopback hosts bypass the refusing proxy, and
		// chromeBlackhole, which resolves to nothing.
		chromedp.Flag("proxy-server", "http://"+proxy),
		chromedp.Flag("proxy-bypass-list", "<-loopback>;localhost;127.0.0.1;[::1];"+chromeBlackhole),
		// localhost is 127.0.0.1 for Chrome, as for the build proof hep reads,
		// keeping the URL's host for HTTP and TLS; nothing else resolves.
		chromedp.Flag("host-resolver-rules", "MAP localhost 127.0.0.1, MAP * ~NOTFOUND, EXCLUDE 127.0.0.1, "+
			"EXCLUDE [::1]"),
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		// Frames of another loopback origin stay in the tab's process, where
		// the interception and the blocking script apply.
		chromedp.Flag("disable-site-isolation-trials", true),
		// Chrome's own requests off loopback that --disable-background-networking
		// leaves on (Chrome 158, named by a net-log's traffic annotations) are
		// turned off: network time, AI Mode eligibility, optimization hints,
		// Safe Browsing's hash-prefix lookups and the search engine preconnect.
		chromedp.Flag("disable-features", "Translate,BlinkGenPropertyTrees,IsolateOrigins,site-per-process,"+
			"NetworkTimeServiceQuerying,AimEnabled,OptimizationHints,SafeBrowsingHashPrefixRealTimeLookups,"+
			"PreconnectToSearch"),
		// No flag turns off the accounts list and the component updater, so
		// they go to chromeBlackhole, as does the autofill lookup of a page's
		// text fields. Not to a loopback address: Chrome isolates the accounts
		// origin, which would move loopback frames out of the tab's process.
		chromedp.Flag("gaia-url", "http://"+chromeBlackhole),
		chromedp.Flag("component-updater", "url-source=http://"+chromeBlackhole),
		chromedp.Flag("autofill-server-url", "http://"+chromeBlackhole),
		chromedp.Flag("disable-popup-blocking", false),
		// The sandbox stays on, also as root.
		chromedp.Flag("no-sandbox", false),
	}
}

// chromeBlackhole is the host Chrome's own unavoidable requests go to: it
// bypasses the proxy and resolves to nothing (host-resolver-rules), so they
// fail before reaching the sink.
const chromeBlackhole = "hep-capture.invalid"

// Launch starts the Chrome at path headless with a temporary profile and
// only the environment env, and refuses a version older than MinChromeMajor.
func Launch(ctx context.Context, path string, env []string) (*Chrome, error) {
	if os.Geteuid() == 0 {
		return nil, fmt.Errorf("%w: hep does not run Chrome as root, where its sandbox cannot start; capture "+
			"as another user", ErrNoChrome)
	}

	sink, err := newSink(ctx)
	if err != nil {
		return nil, err
	}

	options := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(path), chromedp.NoInheritEnv,
		chromedp.Env(env...))
	options = append(options, browserFlags(sink.listener.Addr().String())...)

	allocator, cancelAllocator := chromedp.NewExecAllocator(ctx, options...)
	browserCtx, cancelBrowser := chromedp.NewContext(allocator)
	c := &Chrome{ctx: browserCtx, cancel: []context.CancelFunc{cancelBrowser, cancelAllocator}, sink: sink}

	version, err := chromedp.CallBrowser(browserCtx, browser.GetVersion, cdp.Empty{})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%w: Chrome did not start: %w", ErrNoChrome, err), c.Close())
	}

	name, number, _ := strings.Cut(version.Product, "/")
	major, _, _ := strings.Cut(number, ".")

	if n, err := strconv.Atoi(major); err != nil || n < MinChromeMajor {
		return nil, errors.Join(fmt.Errorf("%w: %s is older than Chrome %d", ErrNoChrome, version.Product,
			MinChromeMajor), c.Close())
	}

	c.product = strings.ToLower(strings.TrimPrefix(name, "Headless")) + "/" + number

	return c, nil
}

// Product names the browser and its version.
func (c *Chrome) Product() string { return c.product }

// Close stops the browser and its refusing proxy.
func (c *Chrome) Close() error {
	for _, cancel := range c.cancel {
		cancel()
	}

	return c.sink.listener.Close()
}

// Shoot loads target at viewport in theme in a fresh browser context (no
// cookies, storage or cache from another capture) and screenshots it. The
// tab's context is a child of the browser's, as chromedp requires; ctx
// cancels it.
//
//nolint:contextcheck // the tab descends from the browser's context; ctx cancels it through AfterFunc.
func (c *Chrome) Shoot(ctx context.Context, target *url.URL, viewport Viewport, theme string) (Shot, error) {
	if !Loopback(target) {
		return Shot{}, fmt.Errorf("%w: capture URLs are http(s) loopback URLs without credentials", ErrRefused)
	}

	tab, cancel := chromedp.NewContext(c.ctx, chromedp.WithNewBrowserContext())
	defer cancel()

	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	s := &shot{}
	if err := chromedp.Listen(tab, s.follow); err != nil {
		return Shot{}, err
	}

	// Before prepare has Chrome pause requests: one paused unheard waits forever.
	go s.intercept(tab, chromedp.Events(tab, fetch.RequestPaused))

	if err := chromedp.Do(tab, prepare(viewport, theme)); err != nil {
		return Shot{}, err
	}

	sunk := c.sink.connections.Load()

	shot, err := s.load(tab, WithTheme(target, theme))
	if err != nil {
		return Shot{}, err
	}

	// Chrome itself sends nothing off loopback (browserFlags): whatever
	// reached the sink came from the page, outside what the tab sees.
	if c.sink.connections.Load() != sunk {
		return Shot{}, fmt.Errorf("%w: the page made a request off loopback during the capture", ErrRefused)
	}

	return shot, nil
}

// shot follows one page.
type shot struct {
	// inflight is the number of requests sent and not yet finished; quiet
	// is when it last changed (UnixNano).
	inflight atomic.Int64
	quiet    atomic.Int64
	// documents counts the main frame's document loads.
	documents atomic.Int64
	// refused is the first request the rules refused.
	refused atomic.Pointer[string]
}

// follow follows the network and navigation events; it runs in the tab's
// reader loop.
func (s *shot) follow(ev any) {
	switch e := ev.(type) {
	case *network.EventRequestWillBeSent:
		s.inflight.Add(1)
	case *network.EventLoadingFinished, *network.EventLoadingFailed:
		s.inflight.Add(-1)
	case *page.EventFrameNavigated:
		if e.Frame != nil && e.Frame.ParentID == "" {
			s.documents.Add(1)
		}

		return
	default:
		return
	}

	s.quiet.Store(time.Now().UnixNano())
}

func (s *shot) refuse(reason string) { s.refused.CompareAndSwap(nil, &reason) }

// intercept lets loopback requests through, and refuses every other request
// and every redirect.
func (s *shot) intercept(tab context.Context, paused iter.Seq2[fetch.EventRequestPaused, error]) {
	for ev, err := range paused {
		if err != nil {
			return
		}

		var callErr error

		switch {
		case !LoopbackString(ev.Request.URL):
			s.refuse("remote request")

			_, callErr = chromedp.Call(tab, fetch.FailRequest, fetch.FailRequestParams{
				RequestID: ev.RequestID, ErrorReason: network.ErrorReasonBlockedByClient,
			})
		case ev.ResponseStatusCode >= 300 && ev.ResponseStatusCode < 400:
			s.refuse("redirect")

			_, callErr = chromedp.Call(tab, fetch.FailRequest, fetch.FailRequestParams{
				RequestID: ev.RequestID, ErrorReason: network.ErrorReasonBlockedByClient,
			})
		case ev.ResponseStatusCode != 0 || ev.ResponseErrorReason != "":
			_, callErr = chromedp.Call(tab, fetch.ContinueResponse,
				fetch.ContinueResponseParams{RequestID: ev.RequestID})
		default:
			_, callErr = chromedp.Call(tab, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: ev.RequestID})
		}

		if callErr != nil && tab.Err() != nil {
			return
		}
	}
}

// blockScript runs before every document of the tab's frames: no
// WebSocket, worker, service worker, WebRTC or popup, as the studio's
// capture context.
const blockScript = `(() => {
  const refuse = function () { throw new DOMException("a hep capture blocks this", "SecurityError"); };
  for (const name of ["WebSocket", "Worker", "SharedWorker", "RTCPeerConnection", "webkitRTCPeerConnection",
    "WebTransport"]) {
    Object.defineProperty(window, name, { value: refuse, configurable: false, writable: false });
  }
  Object.defineProperty(window, "open", { value: () => null, configurable: false, writable: false });
  if ("serviceWorker" in navigator) {
    Object.defineProperty(Navigator.prototype, "serviceWorker", { get: () => undefined, configurable: false });
  }
})();`

// prepare sets up the tab: viewport, theme, reduced motion, no cache, no
// service worker, the blocking script and the request rules.
func prepare(viewport Viewport, theme string) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		steps := []func() error{
			func() error {
				_, err := cdp.Call(ctx, t, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
					Width: int64(viewport.Width), Height: int64(viewport.Height), DeviceScaleFactor: 1,
				})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{
					Features: []*emulation.MediaFeature{
						{Name: "prefers-color-scheme", Value: theme}, {Name: "prefers-reduced-motion", Value: "reduce"},
					},
				})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, network.Enable, network.EnableParams{})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, network.SetCacheDisabled,
					network.SetCacheDisabledParams{CacheDisabled: true})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, network.SetBypassServiceWorker,
					network.SetBypassServiceWorkerParams{Bypass: true})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, page.AddScriptToEvaluateOnNewDocument,
					page.AddScriptToEvaluateOnNewDocumentParams{Source: blockScript})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, fetch.Enable, fetch.EnableParams{Patterns: []*fetch.RequestPattern{
					{URLPattern: "*", RequestStage: fetch.RequestStageRequest},
					{URLPattern: "*", RequestStage: fetch.RequestStageResponse},
				}})

				return err
			},
		}

		for _, step := range steps {
			if err := step(); err != nil {
				return err
			}
		}

		return nil
	})
}

// readyScript waits for fonts, images and two animation frames, as the
// studio's capture does.
const readyScript = `(async () => {
  await document.fonts.ready;
  await Promise.all(Array.from(document.images, (image) => image.decode()));
  await new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  return true;
})()`

// freezeScript does what Playwright's animations: "disabled" does: finite
// animations jump to their end, infinite ones are cancelled; transitions
// and the caret are off.
const freezeScript = `(() => {
  if (!(document.documentElement instanceof HTMLHtmlElement)) throw new TypeError("not an HTML document");
  const style = document.createElement("style");
  style.textContent = "*, *::before, *::after { transition: none !important; caret-color: transparent !important; }";
  document.documentElement.appendChild(style);
  for (const animation of document.getAnimations()) {
    try { animation.finish(); } catch { animation.cancel(); }
  }
  return true;
})()`

// freezeFrames runs freezeScript in every frame of the tab (each in an
// isolated world, which shares the frame's document), as Playwright does.
func freezeFrames() chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
		tree, err := cdp.Call(ctx, t, page.GetFrameTree, cdp.Empty{})
		if err != nil {
			return err
		}

		frames := []*page.FrameTree{tree.FrameTree}
		for len(frames) > 0 {
			frame := frames[0]
			frames = append(frames[1:], frame.ChildFrames...)

			world, err := cdp.Call(ctx, t, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{
				FrameID: frame.Frame.ID, WorldName: "hep-capture",
			})
			if err != nil {
				return err
			}

			reply, err := cdp.Call(ctx, t, cdpruntime.Evaluate, cdpruntime.EvaluateParams{
				Expression: freezeScript, ContextID: world.ExecutionContextID,
			})
			if err != nil {
				return err
			}

			if reply.ExceptionDetails != nil {
				return fmt.Errorf("%w: a frame of the page has no HTML document whose animations a capture can finish",
					ErrRefused)
			}
		}

		return nil
	})
}

// readParts runs partsScript in the page's document, in a world its own
// scripts do not reach.
func readParts(ctx context.Context, t *chromedp.Target) ([]byte, error) {
	tree, err := cdp.Call(ctx, t, page.GetFrameTree, cdp.Empty{})
	if err != nil {
		return nil, err
	}

	world, err := cdp.Call(ctx, t, page.CreateIsolatedWorld, page.CreateIsolatedWorldParams{
		FrameID: tree.FrameTree.Frame.ID, WorldName: "hep-parts",
	})
	if err != nil {
		return nil, err
	}

	reply, err := cdp.Call(ctx, t, cdpruntime.Evaluate, cdpruntime.EvaluateParams{
		Expression: partsScript, ContextID: world.ExecutionContextID, ReturnByValue: new(true),
	})
	if err != nil {
		return nil, err
	}

	if reply.ExceptionDetails != nil {
		return nil, fmt.Errorf("reading what is where on the page: %s", reply.ExceptionDetails.Text)
	}

	var parts string
	if err = sonic.Unmarshal(reply.Result.Value, &parts); err != nil {
		return nil, err
	}

	return []byte(parts), nil
}

// load navigates, checks the document, waits for the page to settle and
// takes the screenshot of that same document.
func (s *shot) load(tab context.Context, target *url.URL) (Shot, error) {
	loadCtx, cancel := context.WithTimeout(tab, loadTimeout)
	defer cancel()

	// Exactly one main document commits from here on: target's.
	documents := s.documents.Load() + 1

	response, err := chromedp.Run(loadCtx, chromedp.NavigateResponse(target.String()))
	if err != nil {
		return Shot{}, s.loadError(err)
	}

	if response == nil || response.Status < 200 || response.Status > 299 {
		status := "no response"
		if response != nil {
			status = "HTTP " + strconv.FormatInt(response.Status, 10)
		}

		return Shot{}, fmt.Errorf("%w: unable to load the page: %s", ErrRefused, status)
	}

	if s.documents.Load() != documents {
		return Shot{}, fmt.Errorf("%w: the page navigated away from %s during the capture", ErrRefused, target.Host)
	}

	err = s.idle(loadCtx, documents)
	if refused := s.refusal(); refused != nil {
		return Shot{}, refused
	}

	if err != nil {
		return Shot{}, err
	}

	if s.documents.Load() != documents {
		return Shot{}, fmt.Errorf("%w: the page navigated away from %s during the capture", ErrRefused, target.Host)
	}

	if _, err = chromedp.Run(loadCtx, chromedp.Evaluate[bool](readyScript, chromedp.EvalAwaitPromise)); err != nil {
		return Shot{}, fmt.Errorf("%w: the page's fonts or images did not load: %w", ErrRefused, err)
	}

	if err = chromedp.Do(loadCtx, freezeFrames()); err != nil {
		return Shot{}, err
	}

	if err = chromedp.Do(loadCtx, chromedp.Sleep(settle)); err != nil {
		return Shot{}, err
	}

	shot, err := chromedp.Run(loadCtx, func(ctx context.Context, t *chromedp.Target) (Shot, error) {
		shot, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format: page.CaptureScreenshotFormatPng, FromSurface: new(true),
		})
		if err != nil {
			return Shot{}, err
		}

		parts, err := readParts(ctx, t)

		return Shot{PNG: shot.Data, Parts: parts}, err
	})
	if err != nil {
		return Shot{}, err
	}

	// The screenshot shows the document loaded from target, nothing that
	// replaced it, and no request was refused meanwhile.
	location, err := chromedp.Run(loadCtx, chromedp.Location())
	if err != nil {
		return Shot{}, err
	}

	if refused := s.refusal(); refused != nil {
		return Shot{}, refused
	}

	if s.documents.Load() != documents || !sameOrigin(location, target) {
		return Shot{}, fmt.Errorf("%w: the page navigated away from %s during the capture", ErrRefused, target.Host)
	}

	return shot, nil
}

func (s *shot) refusal() error {
	if reason := s.refused.Load(); reason != nil {
		return fmt.Errorf("%w: the page made a %s, which a capture refuses", ErrRefused, *reason)
	}

	return nil
}

func (s *shot) loadError(err error) error {
	if refused := s.refusal(); refused != nil {
		return refused
	}

	return fmt.Errorf("%w: unable to load the page: %w", ErrRefused, err)
}

// sameOrigin reports whether raw has target's scheme, host and port.
func sameOrigin(raw string, target *url.URL) bool {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, target.Scheme) {
		return false
	}

	return strings.EqualFold(u.Hostname(), target.Hostname()) && port(u) == port(target)
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}

	if u.Scheme == "https" {
		return "443"
	}

	return "80"
}

// idle waits until no request has been in flight for idleFor, or until the
// main frame commits a document other than the documents-th: a replaced
// document's requests may never end (Chrome 158 reports no end for its
// cancelled favicon request).
func (s *shot) idle(ctx context.Context, documents int64) error {
	tick := time.NewTicker(poll)
	defer tick.Stop()

	for {
		if s.documents.Load() != documents ||
			s.inflight.Load() <= 0 && time.Since(time.Unix(0, s.quiet.Load())) >= idleFor {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: the page did not settle within %v", ErrRefused, loadTimeout)
		case <-tick.C:
		}
	}
}
