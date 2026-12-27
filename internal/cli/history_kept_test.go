package cli_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// leftOut is a history without an OS credential store, whose key is therefore in a
// file below XDG_CONFIG_HOME, with a session and a project left out by forget.
func leftOut(t *testing.T) *chat {
	t.Helper()

	c := newChat(t)
	c.keyring = brokenRing{}
	c.said("default", "s-shop", "a1", "shop kumquat")
	c.said("default", "s-left", "a2", "left kumquat")
	c.transcript("s-client", header("s-client", "/src/client"), person("a3", "client kumquat"))
	c.setup("--exclude-project", "/src/client") // before the first search, and after it

	if _, stderr, code := c.run("", "forget", "--session", "s-left", "--yes"); code != 0 {
		t.Fatalf("forget = %q, %d", stderr, code)
	}

	return c
}

// safe holds that nothing left out is shown, now or after a person turned hep
// history on again.
func (c *chat) safe(after string) {
	c.t.Helper()

	stdout, stderr, code := c.run("", "search", "kumquat")
	if code == 6 {
		if _, stderr, code = c.run("y\n", "on"); code != 0 {
			c.t.Errorf("%s: on = %q, %d", after, stderr, code)
		}

		stdout, stderr, code = c.run("", "search", "kumquat")
	}

	if code != 0 || strings.Contains(stdout, "left kumquat") || strings.Contains(stdout, "client kumquat") {
		c.t.Errorf("%s: a search = %q, %q, %d", after, stdout, stderr, code)
	}
}

// Regression: a command whose shell has other paths than the person's deletes what
// was left out, or gets around it.
func TestHistoryPathVariablesLoseNothing(t *testing.T) {
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "HOME"} {
		for _, command := range [][]string{
			{"search", "kumquat"}, {"show", "1"}, {"forget", "--session", "s-none", "--yes"}, {"off", "--yes"}, {"on"}, {"shutdown"}, {"status"},
		} {
			t.Run(name+" "+command[0], func(t *testing.T) {
				c := leftOut(t)

				c.env = config.Source{"HOME": c.home, "OMPCODE": "1"}
				c.env[name] = filepath.Join(c.home, "elsewhere")

				answers := ""
				if command[0] == "on" {
					answers = "y\n"
				}

				if stdout, _, _ := c.run(
					answers,
					command...); strings.Contains(stdout, "left kumquat") ||
					strings.Contains(stdout, "client kumquat") {
					t.Errorf("it shows what is left out: %q", stdout)
				}

				c.env = nil

				// The process's files are found all the same, and nothing else is touched.
				deletes := name == "XDG_STATE_HOME" || name == "XDG_RUNTIME_DIR"
				if _, err := os.Stat(
					filepath.Join(c.dir(), "history.db"),
				); command[0] == "off" &&
					deletes != os.IsNotExist(err) {
					t.Errorf("after off with another %s: %v", name, err)
				}

				c.safe(strings.Join(command, " "))
			})
		}
	}
}

// Regression: off without the key, or beside a damaged or deleted file of hep's,
// loses what was left out, and only whoever ran it hears that.
func TestHistoryOffNeverLosesWhatIsLeftOut(t *testing.T) {
	kept := func(c *chat) string { return c.dir() + "-left-out.json" }
	settings := func(c *chat) string { return c.dir() + "-settings.json" }

	remove := func(t *testing.T, paths ...string) {
		t.Helper()

		for _, path := range paths {
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
		}
	}

	keys := func(c *chat) string { return filepath.Join(c.home, ".config", "hep", "credentials") }

	t.Run("the key is out of reach", func(t *testing.T) {
		c := leftOut(t)
		if err := os.Rename(keys(c), keys(c)+".away"); err != nil {
			t.Fatal(err)
		}

		c.run("", "off", "--yes")

		if err := os.Rename(keys(c)+".away", keys(c)); err != nil {
			t.Fatal(err)
		}

		c.safe("off without the key")
	})

	t.Run("only the history knows, and its key is out of reach", func(t *testing.T) {
		c := leftOut(t)
		remove(t, kept(c), settings(c)) // as an earlier hep left it

		if err := os.Rename(keys(c), keys(c)+".away"); err != nil {
			t.Fatal(err)
		}

		if stdout, stderr, code := c.run(
			"",
			"off",
			"--yes",
		); code != 6 || stdout != "" ||
			!strings.Contains(stderr, "not deleted") {
			t.Errorf("off = %q, %q, %d; want it off and not deleted", stdout, stderr, code)
		}

		if _, _, code := c.run("", "search", "kumquat"); code != 6 {
			t.Errorf("a search after that ended in %d", code)
		}

		if err := os.Rename(keys(c)+".away", keys(c)); err != nil {
			t.Fatal(err)
		}

		if _, stderr, code := c.run("", "off", "--yes"); code != 0 {
			t.Errorf("off once more = %q, %d", stderr, code)
		}

		c.safe("off with the key again")
	})

	t.Run("the list is gone, and the key is out of reach", func(t *testing.T) {
		c := leftOut(t)
		remove(t, kept(c))

		if err := os.Rename(keys(c), keys(c)+".away"); err != nil {
			t.Fatal(err)
		}

		if _, stderr, code := c.run("", "off", "--yes"); code != 6 || !strings.Contains(stderr, "not deleted") {
			t.Errorf("off = %q, %d; want it off and not deleted", stderr, code)
		}

		if err := os.Rename(keys(c)+".away", keys(c)); err != nil {
			t.Fatal(err)
		}

		if _, stderr, code := c.run("y\n", "on"); code != 0 || strings.Contains(stderr, "is lost") {
			t.Errorf("on = %q, %d; the history still knows it", stderr, code)
		}

		c.safe("off without the list")
	})

	t.Run("only the history knew, until a search", func(t *testing.T) {
		c := leftOut(t)
		remove(t, kept(c), settings(c))
		c.search("kumquat")
		remove(t, keys(c))
		c.run("", "off", "--yes")
		c.safe("off without a key")
	})

	t.Run("the list is gone, and the history knows it", func(t *testing.T) {
		c := leftOut(t)
		remove(t, kept(c))
		c.run("", "off", "--yes")

		if _, stderr, code := c.run("y\n", "on"); code != 0 || strings.Contains(stderr, "is lost") {
			t.Errorf("on = %q, %d; nothing is lost", stderr, code)
		}

		c.safe("off without the list, with the key")
	})

	t.Run("the list is gone, and something more is left out", func(t *testing.T) {
		c := leftOut(t)
		remove(t, kept(c))

		if _, stderr, code := c.run("", "forget", "--session", "s-shop", "--yes"); code != 0 {
			t.Fatalf("forget = %q, %d", stderr, code)
		}

		c.run("", "off", "--yes")
		c.safe("forget and off")
	})

	t.Run("a damaged file, and the key is out of reach", func(t *testing.T) {
		c := leftOut(t)
		c.write(kept(c), "{")

		if err := os.Rename(keys(c), keys(c)+".away"); err != nil {
			t.Fatal(err)
		}

		c.run("", "off", "--yes")

		if err := os.Rename(keys(c)+".away", keys(c)); err != nil {
			t.Fatal(err)
		}

		if _, stderr, code := c.run("", "off", "--yes"); code != 0 {
			t.Errorf("off once more = %q, %d", stderr, code)
		}

		c.safe("off twice")
	})

	t.Run("a damaged file", func(t *testing.T) {
		for _, path := range []func(*chat) string{kept, settings} {
			c := leftOut(t)
			c.write(path(c), "{")

			if stdout, stderr, code := c.run(
				"",
				"search",
				"kumquat",
			); code != 6 || stdout != "" ||
				!strings.Contains(stderr, "hep history off") {
				t.Errorf("a search beside it = %q, %q, %d", stdout, stderr, code)
			}

			if _, stderr, code := c.run("", "off", "--yes"); code != 0 {
				t.Errorf("off = %q, %d", stderr, code)
			}

			c.safe("off beside " + filepath.Base(path(c)))
		}
	})

	t.Run("it is lost", func(t *testing.T) {
		for name, lose := range map[string]func(c *chat){
			"with the directory, before off": func(c *chat) {
				remove(t, c.dir(), kept(c))
				c.run("", "off", "--yes")
			},
			"between two times off": func(c *chat) {
				c.run("", "off", "--yes")
				remove(t, kept(c))
				c.run("", "off", "--yes")
			},
			"with the key, before off": func(c *chat) {
				remove(t, keys(c), kept(c))
				c.keyring = nil // a store that answers, and has none
				c.run("", "off", "--yes")
			},
			"with the history's directory": func(c *chat) { remove(t, c.dir(), kept(c)) },
			"by off beside a damaged file": func(c *chat) {
				remove(t, c.dir())
				c.write(kept(c), "{")
				c.run("", "off", "--yes")
			},
		} {
			c := leftOut(t)
			lose(c)

			for range 2 {
				if stdout, _, code := c.run("", "search", "kumquat"); code != 6 || stdout != "" {
					t.Errorf("%s: a search = %q, %d; want nothing read", name, stdout, code)
				}
			}

			_, stderr, code := c.run("y\n", "on")
			if code != 0 || !strings.Contains(stderr, "is lost") || !strings.Contains(stderr, "history.yaml") {
				t.Errorf("%s: on = %q, %d; want the person told", name, stderr, code)
			}

			if found := c.search("kumquat"); len(found.Hits) != 3 {
				t.Errorf("%s: after the person's yes a search lists %v", name, found.entries())
			}
		}
	})
}

// Regression: what is left out is known to the history alone, and goes with it.
func TestHistoryKeepsWhatIsLeftOutBesideItself(t *testing.T) {
	c := leftOut(t)

	if err := os.RemoveAll(c.dir()); err != nil {
		t.Fatal(err)
	}

	if found := c.search("kumquat"); !slices.Equal(found.entries(), []string{"a1"}) {
		t.Errorf("after someone deleted the history a search lists %v", found.entries())
	}
}
