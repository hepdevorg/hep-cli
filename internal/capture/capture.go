// Package capture renders the eight screenshots of a visual proposal (before
// and after, at two viewports and two themes) in the person's installed
// Chrome or Chromium, under the rules of the review studio: loopback URLs
// only, no redirects, no remote subrequests, no WebSockets, no service
// workers, reduced motion, fonts and images ready, two animation frames and a
// short settle before each screenshot.
package capture

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
)

// Viewport is one capture size.
type Viewport struct {
	Name          string
	Width, Height int
}

// The studio's viewports and themes: every visual revision has the eight
// captures of before/after × Viewports × Themes.
var (
	Viewports = []Viewport{{Name: "desktop", Width: 1440, Height: 1000}, {Name: "mobile", Width: 390, Height: 844}}
	Themes    = []string{"light", "dark"}
)

// Browser renders captures.
type Browser interface {
	// Product names the browser and its version, such as "chrome/131.0.6778.85".
	Product() string
	// Shoot loads target (with ?theme=<theme>) at viewport and returns its
	// PNG screenshot.
	Shoot(ctx context.Context, target *url.URL, viewport Viewport, theme string) ([]byte, error)
	// Close stops the browser.
	Close() error
}

// ErrRefused marks a page or a request the capture rules refuse.
var ErrRefused = errors.New("capture")

// Loopback reports whether u is an http(s) URL of this machine without
// credentials: the only URLs a capture loads.
func Loopback(u *url.URL) bool {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return false
	}

	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback))
}

// LoopbackString parses raw and reports whether it is a Loopback URL.
func LoopbackString(raw string) bool {
	u, err := url.Parse(raw)

	return err == nil && Loopback(u)
}

// WithTheme is target with its theme query parameter set, as the studio
// loads it.
func WithTheme(target *url.URL, theme string) *url.URL {
	themed := *target
	query := themed.Query()
	query.Set("theme", theme)
	themed.RawQuery = query.Encode()

	return &themed
}
