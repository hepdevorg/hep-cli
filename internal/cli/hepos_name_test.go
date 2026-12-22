package cli_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// greenHepos is the name on a terminal with 16 or 256 colors.
const greenHepos = "hep\x1b[32mos\x1b[m"

// drawnGreenHepos is greenHepos as a terminal UI draws it, perhaps with other
// attributes beside the color.
var drawnGreenHepos = regexp.MustCompile(`hep(?:\x1b\[[\d;]*m)*\x1b\[(?:[\d;]*;)?32mos`)

// TestHeposIsGreenOnATerminal: where hep names hepos to a person, it is in the
// brand's color. The same commands elsewhere, and with NO_COLOR, have none.
func TestHeposIsGreenOnATerminal(t *testing.T) {
	t.Parallel()

	steps := []struct {
		args []string
		// want is in stdout, or in stderr for what hep says while it waits.
		want, stderr []string
	}{
		{
			args: []string{"login"}, want: []string{"Signed in to hepos (QA) as "},
			stderr: []string{"To sign hep in to hepos (QA), open"},
		},
		{args: []string{"workspaces", "use", betaWorkspace}, want: []string{"for all terminals in hepos (QA)."}},
		{
			args: []string{"install", "gateway", "--yes", "--harness", "claude-code"},
			want: []string{"hepos Gateway (QA) (hep-qa-infra):"},
		},
		{
			args: []string{"install", "hepm", "--yes", "--harness", "codex", "--auth", "login"},
			want: []string{"hepos MCP Gateway (MCP server "},
		},
		{args: []string{"status"}, want: []string{
			"hepos Gateway (QA) (hep-qa-infra)",
			"hepos MCP Gateway (MCP server ",
			"hepos Registry (",
			"hepos Brain reads\n",
		}},
		{args: []string{"uninstall", "hepm", "--yes"}},
		{args: []string{"uninstall", "gateway", "--yes", "--logout"}, want: []string{"Signed hep out of hepos (QA)."}},
		{args: []string{"login"}},
		{args: []string{"logout"}, want: []string{"Signed hep out of hepos (QA)."}},
		{args: []string{"logout"}, want: []string{"hep was not signed in to hepos (QA)."}},
	}

	for name, tc := range map[string]struct {
		env      config.Source
		terminal bool
	}{
		"terminal": {env: config.Source{"TERM": "xterm-256color", "LANG": "C.UTF-8"}, terminal: true},
		"NO_COLOR": {env: config.Source{"TERM": "xterm-256color", "LANG": "C.UTF-8", "NO_COLOR": "1"}, terminal: true},
		"pipe":     {env: config.Source{"TERM": "xterm-256color", "LANG": "C.UTF-8"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newFixture(t)
			f.env, f.terminal = tc.env, tc.terminal
			colored := name == "terminal"

			for _, step := range steps {
				stdout, stderr, code := f.run("", step.args...)
				if code != 0 {
					t.Fatalf("%q = %d: %s", step.args, code, stderr)
				}

				for i, want := range append(step.want, step.stderr...) {
					out := stdout
					if i >= len(step.want) {
						out = stderr
					}

					if colored {
						want = strings.Replace(want, "hepos", greenHepos, 1)
					}

					if !strings.Contains(out, want) {
						t.Errorf("%q: no %q in\n%q", step.args, want, out)
					}
				}

				if !colored && strings.Contains(stdout+stderr, "\x1b") {
					t.Errorf("%q has escapes:\n%q", step.args, stdout+stderr)
				}
			}
		})
	}
}

// TestPickerNamesHeposInGreen: the terminal UI's title and rows, and the
// numbered prompt's, keep their own style around the name.
func TestPickerNamesHeposInGreen(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	term := f.openTTY()
	f.env["LANG"] = "C.UTF-8"

	done := term.start(f, "install")
	term.expect("enter confirm")

	// The renderer writes its own escapes: the title and the three products.
	if drawn := len(drawnGreenHepos.FindAllString(term.seen, -1)); drawn != 4 {
		t.Errorf("the picker shows %d green names in\n%q", drawn, term.seen)
	}

	// The answer keeps the title.
	term.keys(keyEnter)
	term.expect("Connect these harnesses to")

	_, answer, _ := strings.Cut(term.seen, "✓")
	if answer, _, _ = strings.Cut(answer, "=="); !drawnGreenHepos.MatchString(answer) {
		t.Errorf("the picker's answer has no green name: %q", answer)
	}

	term.keys("\x03")
	term.exit(done)

	f = newFixture(t)
	f.env, f.terminal = config.Source{"TERM": "xterm-256color", "LANG": "C.UTF-8"}, true

	_, stderr, _ := f.run("q\n", "install")
	for _, want := range []string{"Set up these " + greenHepos + " products:", "[x] " + greenHepos + " Gateway: "} {
		if !strings.Contains(stderr, want) {
			t.Errorf("numbered prompt: no %q in\n%q", want, stderr)
		}
	}
}

// TestInstallTitlesNameHeposInGreen: the title before each of several
// products, and the Registry's.
func TestInstallTitlesNameHeposInGreen(t *testing.T) {
	t.Parallel()

	f, _ := newRegistryFixture(t)
	f.env["TERM"], f.env["LANG"] = "xterm-256color", "C.UTF-8"
	args := []string{"--yes", "--agent", "reviewer", "--harness", "claude-code"}

	// The first install takes the key from a pipe.
	if _, stderr, code := f.installRegistryKey(testKey, append([]string{"--key-stdin"}, args...)...); code != 0 {
		t.Fatalf("install registry = %d: %s", code, stderr)
	}

	f.terminal = true

	stdout, stderr, code := f.installRegistryKey("", args...)
	if code != 0 || !strings.Contains(stdout, greenHepos+" Registry:\n") {
		t.Errorf("install registry = %d: %q, %q", code, stdout, stderr)
	}

	// The Registry has nothing picked, which only ends its own part.
	_, stderr, _ = f.run("", "install", "--yes", "--dry-run", "--harness", "claude-code")
	if !strings.Contains(stderr, "\n== "+greenHepos+" Gateway\n") ||
		!strings.Contains(stderr, "\n== "+greenHepos+" Registry\n") {
		t.Errorf("install titles = %q", stderr)
	}
}
