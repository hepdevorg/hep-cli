// Package style colors hep's text output for people. A command asks For its
// stdout once and writes through the Style it gets: the same calls give plain
// text wherever colors are not wanted.
package style

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// The brand green of the "os" in hepos, hep-design-system's --brand-os in
// sRGB: oklch(0.56 0.17 148) on light, oklch(0.8 0.13 145) on dark.
const (
	brandOnLight = "#008e32"
	brandOnDark  = "#86d489"
)

// Style writes hep's output with colors and emoji. The zero Style is plain: it
// adds nothing to any text.
type Style struct {
	os lipgloss.Style
	on bool
}

// For is the Style of an output: plain unless it is a terminal that shows
// colors and UTF-8 and the person did not turn colors off (NO_COLOR).
func For(source config.Source, terminal bool) Style {
	profile := colorprofile.Env(source.Environ())
	if !terminal || source.Get("TERM") == "" || source["NO_COLOR"] != "" || profile < colorprofile.ANSI ||
		!utf8Locale(source) {
		return Style{}
	}

	green := lipgloss.NewStyle().Foreground(lipgloss.Green)

	if profile == colorprofile.TrueColor {
		brand := brandOnDark
		if lightBackground(source) {
			brand = brandOnLight
		}

		green = lipgloss.NewStyle().Foreground(lipgloss.Color(brand))
	}

	return Style{os: green, on: true}
}

// utf8Locale reports whether the locale's characters are UTF-8, by the first
// variable that is set, as setlocale reads them.
func utf8Locale(source config.Source) bool {
	for _, name := range [...]string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if locale := strings.ToLower(source.Get(name)); locale != "" {
			return strings.Contains(locale, "utf-8") || strings.Contains(locale, "utf8")
		}
	}

	return false
}

// lightBackground is what COLORFGBG ("foreground;background", in ANSI colors)
// tells; most terminals that do not set it are dark. Asking the terminal
// itself would wait for its answer on stdin.
func lightBackground(source config.Source) bool {
	colors := source.Get("COLORFGBG")
	background := colors[strings.LastIndexByte(colors, ';')+1:]

	return background == "7" || background == "15"
}

func (s Style) render(style lipgloss.Style, text string) string {
	if !s.on || text == "" {
		return text
	}

	return style.Render(text)
}

// Hepos is the product name, its "os" in the brand green.
func (s Style) Hepos() string { return "hep" + s.render(s.os, "os") }

// Named is text with its first "hepos" as Hepos writes it.
func (s Style) Named(text string) string { return s.NamedIn(lipgloss.NewStyle(), text) }

// NamedIn is Named for text in the style around, which plain output keeps as
// it is: it belongs to who draws the rest.
func (s Style) NamedIn(around lipgloss.Style, text string) string {
	before, after, found := strings.Cut(text, "hepos")
	if !s.on || !found {
		return around.Render(text)
	}

	// Each part ends its own colors, so the name cannot end those around it.
	named := around.Render(before+"hep") + around.Foreground(s.os.GetForeground()).Render("os")
	if after != "" {
		named += around.Render(after)
	}

	return named
}

// Amount is a figure to find first, such as a price.
func (s Style) Amount(text string) string { return s.render(lipgloss.NewStyle().Bold(true), text) }

// Note is text a person can skip.
func (s Style) Note(text string) string { return s.render(lipgloss.NewStyle().Faint(true), text) }

// Warn is something to look at.
func (s Style) Warn(text string) string {
	return s.render(lipgloss.NewStyle().Foreground(lipgloss.Yellow), text)
}

// Label is text after its emoji, or text alone in plain output.
func (s Style) Label(emoji, text string) string {
	if !s.on {
		return text
	}

	return emoji + " " + text
}

// Width is how many columns text takes, colors not counted.
func Width(text string) int { return lipgloss.Width(text) }
