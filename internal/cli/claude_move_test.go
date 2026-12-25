package cli_test

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/edit"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const claudeKnownFile = ".claude/plugins/known_marketplaces.json"

// claudeFailure is how the fixture's claude fails to add a marketplace.
type claudeFailure int

const (
	claudeWorks claudeFailure = iota
	claudeOffline
	// claudeLate adds it, and then reports a failure.
	claudeLate
	// claudeHalf is stopped before it writes the settings entry.
	claudeHalf
)

const (
	formerEntry = `{"source":{"repo":"hepdevorg/hep-plugin","source":"github"}}`
	movedEntry  = `{"source":{"repo":"hepdevorg/hep-plugins","source":"github"}}`
	// movedAuto is movedEntry as hep writes it.
	movedAuto = `{"autoUpdate":true,"source":{"repo":"hepdevorg/hep-plugins","source":"github"}}`
	addMoved  = "claude plugin marketplace add hepdevorg/hep-plugins"
)

// movingClaude makes the fixture's claude keep marketplaces as Claude Code
// 2.1.353 does: it refuses to add one from another source than its settings
// entry names, and writes an entry without autoUpdate.
func (f *fixture) movingClaude(fails *claudeFailure) {
	f.t.Helper()

	f.onHarness = func(name string, args []string) error {
		repo, adds := strings.CutPrefix(strings.Join(args, " "), "plugin marketplace add ")
		if name != "claude" || !adds || f.env["CLAUDE_CONFIG_DIR"] != "" {
			return nil
		}

		settings := []byte(f.read(claudeSettingsFile))

		declared, found, err := edit.JSONGet(settings, "extraKnownMarketplaces", "hepos", "source", "repo")
		if err != nil {
			return err
		}

		if found && string(declared) != `"`+repo+`"` {
			return errors.New("its source doesn't match its extraKnownMarketplaces entry")
		}

		if *fails == claudeOffline {
			return errors.New("could not read from remote repository")
		}

		entry := `{"source":{"source":"github","repo":"` + repo + `"}}`
		f.write(claudeKnownFile, `{"hepos":`+entry+"}\n")

		if *fails == claudeHalf {
			return errors.New("signal: killed")
		}

		if settings, err = edit.JSONSet(settings, []byte(entry), "extraKnownMarketplaces", "hepos"); err != nil {
			return err
		}

		if err = os.WriteFile(f.path(claudeSettingsFile), settings, 0o600); err == nil && *fails == claudeLate {
			err = errors.New("signal: killed")
		}

		return err
	}
}

// marketplace is the hepos marketplace's entry in Claude Code's settings.
func (f *fixture) marketplace() string {
	f.t.Helper()

	entry, err := sonic.ConfigStd.Marshal(f.claudeUserSettings().Marketplaces["hepos"])
	if err != nil {
		f.t.Fatal(err)
	}

	return string(entry)
}

// TestClaudeMarketplaceMoves: hep moves a marketplace Claude Code has from
// the plugin's former repository without removing it, which would delete the
// plugins' data. While Claude Code cannot, the entry keeps naming the former
// one, or the plugins would stop loading; and an uninstall does not bring it
// back once moved.
func TestClaudeMarketplaceMoves(t *testing.T) {
	t.Parallel()

	for name, known := range map[string]string{
		"by name":    formerEntry,
		"by address": `{"source":{"source":"git","url":"git@github.com:hepdevorg/hep-plugin.git"}}`,
	} {
		for _, auth := range []string{"key", "login"} {
			t.Run(name+" "+auth, func(t *testing.T) {
				t.Parallel()

				f := newFixture(t)
				f.models = claudeModelList
				fails := claudeOffline
				f.movingClaude(&fails)
				f.write(claudeKnownFile, `{"hepos":`+known+"}\n")
				f.write(".claude/plugins/installed_plugins.json",
					`{"version":2,"plugins":{"hep@hepos":[{"scope":"user"}],"hep-qa@hepos":[{"scope":"user"}]}}`+"\n")
				f.write(claudeSettingsFile, `{"extraKnownMarketplaces":{"hepos":`+known+
					`},"enabledPlugins":{"hep-qa@hepos":true}}`+"\n")

				args, stdin := []string{"install", "--yes", "--harness", "claude-code", "--auth", auth}, ""
				if auth == "login" {
					f.login()
				} else {
					args, stdin = append(args, "--key-stdin"), testKey
				}

				_, stderr, code := f.run(stdin, args...)
				if code != int(exit.Failure) || !strings.Contains(stderr, "Claude Code keeps the plugin it has") {
					t.Fatalf("offline: exit %d: %s", code, stderr)
				}

				if want := strings.Trim(sorted(t, known), "{}"); !strings.Contains(f.marketplace(), want) {
					t.Errorf("offline, the entry = %s, want the source %s", f.marketplace(), want)
				}

				fails, *f.ran = claudeWorks, nil

				if _, stderr, code = f.run(stdin, args...); code != 0 ||
					!strings.Contains(stderr, "moving Claude Code to it") {
					t.Fatalf("install: exit %d: %s", code, stderr)
				}

				if want := []string{
					addMoved, "claude plugin update hep-qa@hepos", "claude plugin update hep@hepos",
				}; !reflect.DeepEqual(*f.ran, want) {
					t.Errorf("claude ran %q, want %q", *f.ran, want)
				}

				if got := f.marketplace(); got != movedAuto {
					t.Errorf("the entry = %s, want %s", got, movedAuto)
				}

				*f.ran = nil
				before := f.snapshot()

				if stdout, stderr, code := f.run(
					stdin,
					args...); code != 0 ||
					!strings.Contains(stdout, "up to date") ||
					len(*f.ran) != 0 {
					t.Errorf("re-install: exit %d: %s%s; claude ran %q", code, stdout, stderr, *f.ran)
				}

				assertSame(t, before, f.snapshot(), "re-install")

				if _, stderr, code := f.run(
					"",
					"uninstall",
					"--harness",
					"claude-code",
					"--yes",
				); code != 0 {
					t.Fatalf("uninstall: exit %d: %s", code, stderr)
				}

				if got := f.marketplace(); got != movedEntry {
					t.Errorf("after uninstall the entry = %s, want %s", got, movedEntry)
				}

				if len(*f.ran) != 0 {
					t.Errorf("uninstall ran %q for what the person had installed", *f.ran)
				}
			})
		}
	}
}

// formerClaude is a fixture whose Claude Code has the marketplace from the
// former repository, with plugins installed from it, and a first install of
// hep's that could not move it.
func formerClaude(t *testing.T, plugins string) (f *fixture, fails *claudeFailure, install []string) {
	t.Helper()

	f = newFixture(t)
	f.models = claudeModelList
	fails = new(claudeOffline)
	f.movingClaude(fails)
	f.write(claudeKnownFile, `{"hepos":`+formerEntry+"}\n")
	f.write(".claude/plugins/installed_plugins.json", `{"version":2,"plugins":{`+plugins+"}}\n")
	f.write(claudeSettingsFile, `{"extraKnownMarketplaces": {"hepos": `+formerEntry+`}, "theme": "dark"}`+"\n")

	install = []string{
		"install", "--yes", "--harness", "claude-code", "--auth", "key", "--key-stdin",
	}

	if _, stderr, code := f.run(testKey, install...); code != int(exit.Failure) {
		t.Fatalf("offline install: exit %d: %s", code, stderr)
	}

	*fails, *f.ran = claudeWorks, nil

	return f, fails, install
}

const installedQA = `"hep-qa@hepos":[{"scope":"user","version":"0.12.1"}]`

// declare sets the marketplace's entry in Claude Code's settings, or removes
// it (entry "").
func (f *fixture) declare(entry string) {
	f.t.Helper()

	settings, err := []byte(f.read(claudeSettingsFile)), error(nil)
	if entry == "" {
		settings, err = edit.JSONDeletePrune(settings, "extraKnownMarketplaces", "hepos")
	} else {
		settings, err = edit.JSONSet(settings, []byte(entry), "extraKnownMarketplaces", "hepos")
	}

	if err != nil {
		f.t.Fatal(err)
	}

	f.write(claudeSettingsFile, string(settings))
}

// TestClaudeMoveCutShort: a move that was killed halfway, or that the person
// made with Claude Code's commands, is no edit that hep refuses to touch; a
// person's own autoUpdate still is.
func TestClaudeMoveCutShort(t *testing.T) {
	t.Parallel()

	for name, state := range map[string]struct{ known, entry, after string }{
		"entry taken out":     {formerEntry, "", formerEntry},
		"marketplace added":   {movedEntry, movedEntry, movedEntry},
		"plugins not updated": {movedEntry, movedAuto, movedEntry},
		"added, no entry":     {movedEntry, "", movedEntry},
		"former entry back":   {movedEntry, strings.Replace(movedAuto, "plugins", "plugin", 1), movedEntry},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			for _, uninstall := range []bool{false, true} {
				f, _, install := formerClaude(t, installedQA)
				f.write(claudeKnownFile, `{"hepos":`+state.known+"}\n")
				f.declare(state.entry)

				args, want := install, movedAuto
				if uninstall {
					args, want = []string{"uninstall", "--harness", "claude-code", "--yes"}, state.after
				}

				if _, stderr, code := f.run(testKey, args...); code != 0 {
					t.Fatalf("%s: exit %d: %s", args[0], code, stderr)
				}

				if got := f.marketplace(); got != want {
					t.Errorf("%s: the entry = %s, want %s", args[0], got, want)
				}
			}
		})
	}
}

// TestClaudeMarketplaceStaysThePersons: what a person changed in the entry
// is refused as any other edit, before a move and after it.
func TestClaudeMarketplaceStaysThePersons(t *testing.T) {
	t.Parallel()

	const fork = `{"source":{"repo":"me/hep-plugins","source":"github"}}`

	for name, state := range map[string]struct {
		known, entry string
		moved        bool
	}{
		"autoUpdate off":           {movedEntry, strings.Replace(movedAuto, "true", "false", 1), false},
		"a fork":                   {fork, fork, false},
		"a fork after the move":    {fork, fork, true},
		"no autoUpdate afterwards": {movedEntry, movedEntry, true},
		"no entry afterwards":      {movedEntry, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, _, install := formerClaude(t, installedQA)

			if state.moved {
				if _, stderr, code := f.run(testKey, install...); code != 0 {
					t.Fatalf("move: exit %d: %s", code, stderr)
				}
			}

			f.write(claudeKnownFile, `{"hepos":`+state.known+"}\n")
			f.declare(state.entry)

			before := f.snapshot()

			if _, stderr, code := f.run(testKey, install...); code != int(exit.Conflict) {
				t.Errorf("install: exit %d: %s", code, stderr)
			}

			assertSame(t, before, f.snapshot(), "a refused install")
		})
	}
}

// TestClaudeMoveIsKept: whatever puts the settings from before hep back after
// a move, they name the repository the marketplace is in now.
func TestClaudeMoveIsKept(t *testing.T) {
	t.Parallel()

	for name, leave := range map[string]func(f *fixture, install []string) []string{
		"project scope": func(_ *fixture, install []string) []string {
			return append(slices.Clone(install), "--scope", "project")
		},
		"another configuration": func(f *fixture, install []string) []string {
			f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path("other-claude")}

			return install
		},
		"uninstall for another configuration": func(f *fixture, _ []string) []string {
			f.env = map[string]string{"CLAUDE_CONFIG_DIR": f.path("other-claude")}

			return []string{"uninstall", "--harness", "claude-code", "--yes"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f, _, install := formerClaude(t, installedQA)
			if _, stderr, code := f.run(testKey, install...); code != 0 {
				t.Fatalf("move: exit %d: %s", code, stderr)
			}

			args := leave(f, install)
			if _, stderr, code := f.run(testKey, args...); code != 0 {
				t.Fatalf("%q: exit %d: %s", args, code, stderr)
			}

			if got := f.marketplace(); got != movedEntry {
				t.Errorf("the entry = %s, want %s", got, movedEntry)
			}
		})
	}
}

// TestClaudeMoveFailureRestoresTheFile: a move that fails leaves the person's
// settings byte for byte, so an uninstall does too, and no copy of them.
func TestClaudeMoveFailureRestoresTheFile(t *testing.T) {
	t.Parallel()

	f, fails, install := formerClaude(t, installedQA)
	*fails = claudeOffline
	before := f.snapshot()

	if _, stderr, code := f.run(testKey, install...); code != int(exit.Failure) {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	assertSame(t, before, f.snapshot(), "a second failed move")

	if _, stderr, code := f.run("", "uninstall", "--harness", "claude-code", "--yes"); code != 0 ||
		strings.Contains(stderr, "byte for byte") {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	if got, want := f.read(claudeSettingsFile),
		`{"extraKnownMarketplaces": {"hepos": `+formerEntry+`}, "theme": "dark"}`+"\n"; got != want {
		t.Errorf("settings after uninstall = %s, want %s", got, want)
	}
}

// TestClaudeMoveInstallsThePlugin: the plugin that the first install could
// not install comes with the move, once, and uninstall removes it.
func TestClaudeMoveInstallsThePlugin(t *testing.T) {
	t.Parallel()

	f, _, install := formerClaude(t, "")

	if _, stderr, code := f.run(testKey, install...); code != 0 {
		t.Fatalf("install: exit %d: %s", code, stderr)
	}

	f.write(".claude/plugins/installed_plugins.json", `{"version":2,"plugins":{`+installedQA+"}}\n")

	if _, stderr, code := f.run(testKey, install...); code != 0 {
		t.Fatalf("re-install: exit %d: %s", code, stderr)
	}

	if _, stderr, code := f.run("", "uninstall", "--harness", "claude-code", "--yes"); code != 0 {
		t.Fatalf("uninstall: exit %d: %s", code, stderr)
	}

	if want := []string{
		addMoved,
		"claude plugin install hep-qa@hepos --scope user",
		"claude plugin uninstall hep-qa@hepos --scope user",
	}; !reflect.DeepEqual(*f.ran, want) {
		t.Errorf("claude ran %q, want %q", *f.ran, want)
	}
}

// TestClaudeMoveLandsLate: Claude Code added the marketplace and still
// reported a failure. Putting the former entry back would break the plugin.
func TestClaudeMoveLandsLate(t *testing.T) {
	t.Parallel()

	for _, failure := range []claudeFailure{claudeLate, claudeHalf} {
		f, fails, install := formerClaude(t, installedQA)
		*fails = failure

		if _, stderr, code := f.run(testKey, install...); code != 0 || strings.Contains(stderr, "failed") {
			t.Fatalf("%d: install: exit %d: %s", failure, code, stderr)
		}

		if got := f.marketplace(); got != movedAuto {
			t.Errorf("%d: the entry = %s, want %s", failure, got, movedAuto)
		}
	}
}

// sorted is JSON text with its keys in order.
func sorted(t *testing.T, text string) string {
	t.Helper()

	var value any
	if err := sonic.ConfigStd.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err)
	}

	out, err := sonic.ConfigStd.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}
