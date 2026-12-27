// Package capture renders screenshots of a visual proposal (before and
// each after, at two viewports and two themes) in the person's installed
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

// The studio's viewports and themes: each preview needs all four captures.
var (
	Viewports = []Viewport{{Name: "desktop", Width: 1440, Height: 1000}, {Name: "mobile", Width: 390, Height: 844}}
	Themes    = []string{"light", "dark"}
)

// Browser renders captures.
type Browser interface {
	// Product names the browser and its version, such as "chrome/131.0.6778.85".
	Product() string
	// Shoot loads target (with ?theme=<theme>) at viewport and returns its
	// screenshot and what is where on it.
	Shoot(ctx context.Context, target *url.URL, viewport Viewport, theme string) (Shot, error)
	// Close stops the browser.
	Close() error
}

// Shot is one capture: the PNG, and what is where on it (a JSON document),
// so a person can point at a part of the picture.
type Shot struct{ PNG, Parts []byte }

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

// chromeVariables are the environment variables Chrome gets: what it needs
// to start and render, never hep's own HEP_* (keys) or anything else.
var chromeVariables = []string{
	"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "DISPLAY", "WAYLAND_DISPLAY",
	"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "FONTCONFIG_FILE", "FONTCONFIG_PATH",
	"LD_LIBRARY_PATH", "SYSTEMROOT", "TEMP", "TMP", "LOCALAPPDATA", "APPDATA", "USERPROFILE", "PROGRAMFILES",
}

// ChromeEnv is the environment Chrome starts with, read through get.
func ChromeEnv(get func(string) string) []string {
	env := make([]string, 0, len(chromeVariables))

	for _, name := range chromeVariables {
		if value := get(name); value != "" {
			env = append(env, name+"="+value)
		}
	}

	return env
}
