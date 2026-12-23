package style_test

import (
	"maps"
	"testing"

	"charm.land/lipgloss/v2"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/style"
)

func TestPlainWhereColorsAreNotWanted(t *testing.T) {
	t.Parallel()

	terminal := config.Source{"TERM": "xterm-256color", "COLORTERM": "truecolor", "LANG": "en_US.UTF-8"}

	for name, tc := range map[string]struct {
		change config.Source
		pipe   bool
	}{
		"not a terminal":        {pipe: true},
		"a pipe with force":     {pipe: true, change: config.Source{"CLICOLOR_FORCE": "1", "TTY_FORCE": "1"}},
		"NO_COLOR":              {change: config.Source{"NO_COLOR": "1"}},
		"NO_COLOR of any value": {change: config.Source{"NO_COLOR": "please"}},
		"a dumb terminal":       {change: config.Source{"TERM": "dumb"}},
		"no terminal type":      {change: config.Source{"TERM": ""}},
		"the C locale":          {change: config.Source{"LC_ALL": "C"}},
		"a Latin-1 locale":      {change: config.Source{"LC_CTYPE": "de_DE.ISO-8859-1"}},
		"no locale":             {change: config.Source{"LANG": ""}},
	} {
		source := maps.Clone(terminal)
		maps.Copy(source, tc.change)

		s := style.For(source, !tc.pipe)
		if got := s.Label("💰", s.Hepos()+s.Amount(" $1")+s.Note(" n")+s.Warn(" w")); got != "hepos $1 n w" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestHeposInTheBrandGreen(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		source config.Source
		want   string
	}{
		"true color, dark": {
			source: config.Source{"TERM": "xterm-256color", "COLORTERM": "truecolor", "LANG": "C.utf8"},
			want:   "hep\x1b[38;2;134;212;137mos\x1b[m",
		},
		"true color, light": {
			source: config.Source{
				"TERM": "xterm-256color", "COLORTERM": "24bit", "LC_ALL": "en_US.UTF-8", "COLORFGBG": "0;default;15",
			},
			want: "hep\x1b[38;2;0;142;50mos\x1b[m",
		},
		"Windows Terminal": {
			source: config.Source{"TERM": "xterm-256color", "WT_SESSION": "id", "LANG": "C.UTF-8"},
			want:   "hep\x1b[38;2;134;212;137mos\x1b[m",
		},
		"256 colors": {
			source: config.Source{"TERM": "xterm-256color", "LANG": "en_US.UTF-8"},
			want:   "hep\x1b[32mos\x1b[m",
		},
	} {
		if got := style.For(tc.source, true).Hepos(); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestNamedInKeepsTheStyleAround(t *testing.T) {
	t.Parallel()

	const green = "\x1b[1;32mos\x1b[m"

	bold := lipgloss.NewStyle().Bold(true)
	colored := style.For(config.Source{"TERM": "xterm-256color", "LANG": "C.UTF-8"}, true)

	for text, want := range map[string]string{
		"hepos MCP Gateway":     "\x1b[1mhep\x1b[m" + green + "\x1b[1m MCP Gateway\x1b[m",
		"Set up these: hepos":   "\x1b[1mSet up these: hep\x1b[m" + green,
		"Install into profiles": "\x1b[1mInstall into profiles\x1b[m",
	} {
		if got := colored.NamedIn(bold, text); got != want {
			t.Errorf("NamedIn(%q) = %q, want %q", text, got, want)
		}

		if got := (style.Style{}).NamedIn(bold, text); got != "\x1b[1m"+text+"\x1b[m" {
			t.Errorf("plain NamedIn(%q) = %q", text, got)
		}

		if got := (style.Style{}).Named(text); got != text {
			t.Errorf("plain Named(%q) = %q", text, got)
		}
	}
}
