package capture

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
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
	product string
}

// unreachableProxy is where Chrome sends every request that is not to a
// loopback host: nothing listens on port 1, so it fails in every target of
// the browser (pages, frames, workers, popups), not only where hep watches.
const unreachableProxy = "http://127.0.0.1:1"

// browserFlags confine the whole browser, beyond the tab hep intercepts.
func browserFlags() []chromedp.ExecAllocatorOption {
	return []chromedp.ExecAllocatorOption{
		chromedp.Flag("headless", true),
		chromedp.Flag("hide-scrollbars", true),
		chromedp.Flag("mute-audio", true),
		chromedp.Flag("force-device-scale-factor", "1"),
		// Only exactly these loopback hosts bypass the unreachable proxy.
		chromedp.Flag("proxy-server", unreachableProxy),
		chromedp.Flag("proxy-bypass-list", "<-loopback>;localhost;127.0.0.1;[::1]"),
		chromedp.Flag("host-resolver-rules", "MAP * ~NOTFOUND, EXCLUDE localhost, EXCLUDE 127.0.0.1, EXCLUDE [::1]"),
		chromedp.Flag("force-webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		chromedp.Flag("webrtc-ip-handling-policy", "disable_non_proxied_udp"),
		// Frames of another loopback origin stay in the tab's process, where
		// the interception and the blocking script apply.
		chromedp.Flag("disable-site-isolation-trials", true),
		chromedp.Flag("disable-features", "Translate,BlinkGenPropertyTrees,IsolateOrigins,site-per-process"),
		chromedp.Flag("disable-popup-blocking", false),
		// The sandbox stays on, also as root.
		chromedp.Flag("no-sandbox", false),
	}
}

// Launch starts the Chrome at path headless with a temporary profile and
// only the environment env, and refuses a version older than MinChromeMajor.
func Launch(ctx context.Context, path string, env []string) (*Chrome, error) {
	if os.Geteuid() == 0 {
		return nil, fmt.Errorf("%w: hep does not run Chrome as root, where its sandbox cannot start; capture "+
			"as another user", ErrNoChrome)
	}

	options := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(path), chromedp.NoInheritEnv,
		chromedp.Env(env...))
	options = append(options, browserFlags()...)

	allocator, cancelAllocator := chromedp.NewExecAllocator(ctx, options...)
	browserCtx, cancelBrowser := chromedp.NewContext(allocator)
	c := &Chrome{ctx: browserCtx, cancel: []context.CancelFunc{cancelBrowser, cancelAllocator}}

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

// Close stops the browser.
func (c *Chrome) Close() error {
	for _, cancel := range c.cancel {
		cancel()
	}

	return nil
}

// Shoot loads target at viewport in theme in a fresh browser context (no
// cookies, storage or cache from another capture) and screenshots it. The
// tab's context is a child of the browser's, as chromedp requires; ctx
// cancels it.
//
//nolint:contextcheck // the tab descends from the browser's context; ctx cancels it through AfterFunc.
func (c *Chrome) Shoot(ctx context.Context, target *url.URL, viewport Viewport, theme string) ([]byte, error) {
	if !Loopback(target) {
		return nil, fmt.Errorf("%w: capture URLs are http(s) loopback URLs without credentials", ErrRefused)
	}

	tab, cancel := chromedp.NewContext(c.ctx, chromedp.WithNewBrowserContext())
	defer cancel()

	stop := context.AfterFunc(ctx, cancel)
	defer stop()

	s := &shot{}
	if err := chromedp.Listen(tab, s.follow); err != nil {
		return nil, err
	}

	go s.intercept(tab)

	if err := chromedp.Do(tab, prepare(viewport, theme)); err != nil {
		return nil, err
	}

	return s.load(tab, WithTheme(target, theme))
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
func (s *shot) intercept(tab context.Context) {
	for ev, err := range chromedp.Events(tab, fetch.RequestPaused) {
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
  const style = document.createElement("style");
  style.textContent = "*, *::before, *::after { transition: none !important; caret-color: transparent !important; }";
  document.documentElement.appendChild(style);
  for (const animation of document.getAnimations()) {
    try { animation.finish(); } catch { animation.cancel(); }
  }
  return true;
})()`

// load navigates, checks the document, waits for the page to settle and
// takes the screenshot of that same document.
func (s *shot) load(tab context.Context, target *url.URL) ([]byte, error) {
	loadCtx, cancel := context.WithTimeout(tab, loadTimeout)
	defer cancel()

	response, err := chromedp.Run(loadCtx, chromedp.NavigateResponse(target.String()))
	if err != nil {
		return nil, s.loadError(err)
	}

	if response == nil || response.Status < 200 || response.Status > 299 {
		status := "no response"
		if response != nil {
			status = "HTTP " + strconv.FormatInt(response.Status, 10)
		}

		return nil, fmt.Errorf("%w: unable to load the page: %s", ErrRefused, status)
	}

	documents := s.documents.Load()

	err = s.idle(loadCtx)
	if refused := s.refusal(); refused != nil {
		return nil, refused
	}

	if err != nil {
		return nil, err
	}

	if _, err = chromedp.Run(loadCtx, chromedp.Evaluate[bool](readyScript, chromedp.EvalAwaitPromise)); err != nil {
		return nil, fmt.Errorf("%w: the page's fonts or images did not load: %w", ErrRefused, err)
	}

	if _, err = chromedp.Run(loadCtx, chromedp.Evaluate[bool](freezeScript)); err != nil {
		return nil, err
	}

	if err = chromedp.Do(loadCtx, chromedp.Sleep(settle)); err != nil {
		return nil, err
	}

	shot, err := chromedp.Run(loadCtx, func(ctx context.Context, t *chromedp.Target) ([]byte, error) {
		shot, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format: page.CaptureScreenshotFormatPng, FromSurface: new(true),
		})

		return shot.Data, err
	})
	if err != nil {
		return nil, err
	}

	// The screenshot shows the document loaded from target, nothing that
	// replaced it, and no request was refused meanwhile.
	location, err := chromedp.Run(loadCtx, chromedp.Location())
	if err != nil {
		return nil, err
	}

	if refused := s.refusal(); refused != nil {
		return nil, refused
	}

	if s.documents.Load() != documents || !sameOrigin(location, target) {
		return nil, fmt.Errorf("%w: the page navigated away from %s during the capture", ErrRefused, target.Host)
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

// idle waits until no request has been in flight for idleFor.
func (s *shot) idle(ctx context.Context) error {
	tick := time.NewTicker(poll)
	defer tick.Stop()

	for {
		if s.inflight.Load() <= 0 && time.Since(time.Unix(0, s.quiet.Load())) >= idleFor {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: the page did not settle within %v", ErrRefused, loadTimeout)
		case <-tick.C:
		}
	}
}
