package capture

import (
	"context"
	"errors"
	"fmt"
	"net/url"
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

// Supported Chrome: MinChromeMajor and later (headless mode "new", the
// Fetch response stage and PerformanceNavigationTiming.responseStatus).
const MinChromeMajor = 120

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

// ErrNoChrome is a machine without a Chrome or Chromium hep can find.
var ErrNoChrome = errors.New("no Chrome or Chromium found")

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

// Launch starts the Chrome at path headless, with a temporary profile, and
// refuses a version older than MinChromeMajor.
func Launch(ctx context.Context, path string) (*Chrome, error) {
	options := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(path),
		chromedp.Flag("hide-scrollbars", true),
		chromedp.Flag("mute-audio", true),
		chromedp.Flag("force-device-scale-factor", "1"),
	)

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
	if err := chromedp.Listen(tab, s.count); err != nil {
		return nil, err
	}

	go s.intercept(tab)

	if err := chromedp.Do(tab, prepare(viewport, theme)); err != nil {
		return nil, err
	}

	return s.load(tab, WithTheme(target, theme))
}

// shot follows the requests of one page.
type shot struct {
	// inflight is the number of requests sent and not yet finished; quiet
	// is when it last changed (UnixNano).
	inflight atomic.Int64
	quiet    atomic.Int64
	// refused is the first request the rules refused.
	refused atomic.Pointer[string]
}

// count follows the network events; it runs in the tab's reader loop.
func (s *shot) count(ev any) {
	switch ev.(type) {
	case *network.EventRequestWillBeSent:
		s.inflight.Add(1)
	case *network.EventLoadingFinished, *network.EventLoadingFailed:
		s.inflight.Add(-1)
	default:
		return
	}

	s.quiet.Store(time.Now().UnixNano())
}

// intercept lets loopback requests through, and refuses every other request
// and every redirect.
func (s *shot) intercept(tab context.Context) {
	for ev, err := range chromedp.Events(tab, fetch.RequestPaused) {
		if err != nil {
			return
		}

		refuse := !LoopbackString(ev.Request.URL)

		var err2 error

		switch {
		case refuse || (ev.ResponseStatusCode >= 300 && ev.ResponseStatusCode < 400):
			reason := "redirect"
			if refuse {
				reason = "remote request"
			}

			s.refused.CompareAndSwap(nil, &reason)

			_, err2 = chromedp.Call(tab, fetch.FailRequest, fetch.FailRequestParams{
				RequestID: ev.RequestID, ErrorReason: network.ErrorReasonBlockedByClient,
			})
		case ev.ResponseStatusCode != 0 || ev.ResponseErrorReason != "":
			_, err2 = chromedp.Call(tab, fetch.ContinueResponse, fetch.ContinueResponseParams{RequestID: ev.RequestID})
		default:
			_, err2 = chromedp.Call(tab, fetch.ContinueRequest, fetch.ContinueRequestParams{RequestID: ev.RequestID})
		}

		if err2 != nil && tab.Err() != nil {
			return
		}
	}
}

// blockScript runs before every document: no WebSocket and no service
// worker, as the studio's capture context.
const blockScript = `(() => {
  const refuse = function () { throw new DOMException("hep capture blocks WebSockets", "SecurityError"); };
  Object.defineProperty(window, "WebSocket", { value: refuse, configurable: false, writable: false });
  if ("serviceWorker" in navigator) {
    Object.defineProperty(Navigator.prototype, "serviceWorker", { get: () => undefined, configurable: false });
  }
})();`

// prepare sets up the tab: viewport, theme, reduced motion, no cache, no
// service worker, no WebSocket, and the request rules.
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
				_, err := cdp.Call(
					ctx,
					t,
					network.SetCacheDisabled,
					network.SetCacheDisabledParams{CacheDisabled: true},
				)

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, network.SetBypassServiceWorker,
					network.SetBypassServiceWorkerParams{Bypass: true})

				return err
			},
			func() error {
				_, err := cdp.Call(ctx, t, network.SetBlockedURLs, network.SetBlockedURLsParams{
					URLPatterns: []*network.BlockPattern{
						{URLPattern: "ws://*:*/*", Block: true}, {URLPattern: "wss://*:*/*", Block: true},
					},
				})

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

// freezeScript stops animations and hides the caret for the screenshot.
const freezeScript = `(() => {
  const style = document.createElement("style");
  style.textContent = "*, *::before, *::after { animation-play-state: paused !important; " +
    "transition: none !important; caret-color: transparent !important; }";
  document.documentElement.appendChild(style);
  return true;
})()`

// load navigates, checks the document, waits for the page to settle and
// takes the screenshot.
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

	err = s.idle(loadCtx)
	if reason := s.refused.Load(); reason != nil {
		return nil, fmt.Errorf("%w: the page made a %s, which a capture refuses", ErrRefused, *reason)
	}

	if err != nil {
		return nil, err
	}

	location, err := chromedp.Run(loadCtx, chromedp.Location())
	if err != nil {
		return nil, err
	}

	if !LoopbackString(location) {
		return nil, fmt.Errorf("%w: the page left the loopback origin", ErrRefused)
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

	if reason := s.refused.Load(); reason != nil {
		return nil, fmt.Errorf("%w: the page made a %s, which a capture refuses", ErrRefused, *reason)
	}

	return chromedp.Run(loadCtx, func(ctx context.Context, t *chromedp.Target) ([]byte, error) {
		shot, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
			Format: page.CaptureScreenshotFormatPng, FromSurface: new(true),
		})

		return shot.Data, err
	})
}

func (s *shot) loadError(err error) error {
	if reason := s.refused.Load(); reason != nil {
		return fmt.Errorf("%w: the page made a %s, which a capture refuses", ErrRefused, *reason)
	}

	return fmt.Errorf("%w: unable to load the page: %w", ErrRefused, err)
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
