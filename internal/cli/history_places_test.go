package cli_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Regression: hep says "left out" of a link in a project that is left out, which
// leads elsewhere, and reads the conversations there.
func TestHistoryLeavesOutALinkThatLeadsElsewhere(t *testing.T) {
	c := newChat(t)
	early, elsewhere := filepath.Join(c.home, "early"), filepath.Join(c.home, "elsewhere")
	link, broken, circle := filepath.Join(
		early,
		"link",
	), filepath.Join(
		c.home,
		"broken",
	), filepath.Join(
		c.home,
		"circle",
	)

	err := errors.Join(os.Mkdir(early, 0o700), os.Mkdir(elsewhere, 0o700), os.Symlink(elsewhere, link),
		os.Symlink(filepath.Join(c.home, "gone"), broken), os.Symlink(circle, circle))
	if err != nil {
		t.Fatal(err)
	}

	c.transcript("s1", header("s1", "/src/shop"), person("a1", "shop kumquat"))

	for _, unclear := range []string{broken, circle, filepath.Join(broken, "app")} {
		_, stderr, code := c.run("y\n", "setup", "--exclude-project", unclear)
		if code != 6 || !strings.Contains(stderr, "can't tell where that directory leads") ||
			!strings.Contains(stderr, "Nothing was set up") || c.status().SetUp {
			t.Errorf("setup without %s = %q, %d; want it refused", filepath.Base(unclear), stderr, code)
		}
	}

	alias, aliased := filepath.Join(c.home, "alias"), filepath.Join(c.home, "aliased")
	if err = errors.Join(os.Mkdir(aliased, 0o700), os.Symlink(aliased, alias)); err != nil {
		t.Fatal(err)
	}

	c.setup("--exclude-project", early, "--exclude-project", alias)

	// Where the link led when it was left out stays left out.
	if err = os.Remove(alias); err != nil {
		t.Fatal(err)
	}

	c.transcript("s4", header("s4", aliased), person("a4", "aliased kumquat"))

	if stdout, _, code := c.run("", "forget", "--project", link, "--yes"); code != 0 ||
		!strings.Contains(stdout, "Nothing was stored") {
		t.Errorf("leaving out a link that leads elsewhere = %q, %d", stdout, code)
	}

	if stdout, _, code := c.run("", "forget", "--project", link, "--yes"); code != 0 ||
		!strings.Contains(stdout, "Already left out") {
		t.Errorf("leaving it out again = %q, %d", stdout, code)
	}

	for _, unclear := range []string{broken, circle} {
		stdout, stderr, code := c.run("", "forget", "--project", unclear, "--yes")
		if code != 6 || stdout != "" || !strings.Contains(stderr, "Nothing was forgotten or left out") {
			t.Errorf("forget of %s = %q, %q, %d; want no claim", filepath.Base(unclear), stdout, stderr, code)
		}
	}

	c.transcript("s2", header("s2", elsewhere), person("a2", "elsewhere kumquat"))
	c.transcript("s3", header("s3", filepath.Join(circle, "app")), person("a3", "circle kumquat"))

	found := c.search("kumquat")
	if !slices.Equal(found.entries(), []string{"a1"}) || found.Refresh.Unclear != 1 {
		t.Errorf("a search = %+v, %v; want the unclear session not read, and counted", found.Refresh, found.entries())
	}

	if _, stderr, _ := c.run("", "search", "kumquat"); !strings.Contains(stderr, "1 session not read: hep can't tell") {
		t.Errorf("a search does not say what it can't tell: %q", stderr)
	}
}

// places is a random tree: directories in each other, links between them in
// both directions and through each other, names of nothing, and what is unclear.
type places struct {
	r *rand.Rand
	// clear can be left out; unclear leads nowhere or in a circle.
	clear, unclear []string
}

func newPlaces(t *testing.T, r *rand.Rand, root string) *places {
	t.Helper()

	p := &places{r: r}
	directories := []string{root}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}

	for i := range 7 {
		directory := filepath.Join(directories[r.IntN(len(directories))], "d"+strconv.Itoa(i))
		must(os.Mkdir(directory, 0o700))

		directories = append(directories, directory)
	}

	directories = directories[1:]
	p.clear = slices.Clone(directories)

	for i := range 6 {
		link := filepath.Join(directories[r.IntN(len(directories))], "l"+strconv.Itoa(i))
		to := p.clear[r.IntN(len(p.clear))]

		if r.IntN(2) == 0 {
			relative, err := filepath.Rel(filepath.Dir(link), to)
			must(err)

			// A relative link counts from where its directory really is.
			if _, err = os.Stat(filepath.Join(filepath.Dir(link), relative)); err == nil {
				to = relative
			}
		}

		must(os.Symlink(to, link))

		p.clear = append(p.clear, link)
	}

	for _, place := range slices.Clone(p.clear) {
		if r.IntN(3) == 0 {
			p.clear = append(p.clear, filepath.Join(place, "deleted", "since"))
		}
	}

	broken, circle := filepath.Join(directories[0], "broken"), filepath.Join(directories[1], "circle")
	must(os.Symlink(filepath.Join(root, "gone"), broken))
	must(os.Symlink(circle, circle))

	p.unclear = []string{broken, circle}

	return p
}

func (p *places) any() string { return p.clear[p.r.IntN(len(p.clear))] }

// leads is the test's own idea of where a path leads: the longest part that
// exists as the system resolves it, and the rest as it is.
func leads(path string) string {
	for rest := ""; ; {
		if target, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(target, rest)
		}

		if path == filepath.Dir(path) {
			return filepath.Join(path, rest)
		}

		path, rest = filepath.Dir(path), filepath.Join(filepath.Base(path), rest)
	}
}

func below(path, directory string) bool {
	rel, err := filepath.Rel(directory, path)

	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// Regression: what hep says of a directory differs from what it does. Whatever
// the tree and the order of exclusions: a session in a directory hep said is left
// out is not in the history, by whatever name it records; and each session that is
// not there is in a project that status lists.
func TestHistoryLeftOutProperty(t *testing.T) {
	for seed := range uint64(8) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()

			c := newChat(t)
			c.plain = true

			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			p := newPlaces(t, rand.New(rand.NewPCG(seed, 7)), root) //nolint:gosec // G404: repeatable test values.
			sessions := map[string][]string{}
			start := func(directories ...string) {
				id := fmt.Sprintf("s%03d", len(sessions))
				sessions[id] = directories
				c.transcript(id, alsoIn(id, directories[0], directories[1:]...), person("a"+id, "kumquat "+id))
			}

			start("/src/shop")

			for range 6 {
				start(p.any())
			}

			// Some at setup, the rest later and in any order.
			var said, args []string

			for _, place := range []string{p.any(), p.any()} {
				if _, err = os.Stat(place); err == nil {
					said, args = append(said, place), append(args, "--exclude-project", place)
				}
			}

			c.setup(args...)

			for range 5 {
				place := p.any()

				_, stderr, code := c.run("", "forget", "--project", place, "--yes")
				if _, err = os.Stat(place); code == 0 {
					said = append(said, place)
				} else if code != 3 || err == nil {
					t.Fatalf("leaving out a directory = %q, %d", stderr, code)
				}

				before := c.status().Excluded.Projects
				if _, stderr, code = c.run("", "forget", "--project", p.unclear[p.r.IntN(2)], "--yes"); code != 6 ||
					!slices.Equal(c.status().Excluded.Projects, before) {
					t.Fatalf("leaving out what leads nowhere = %q, %d", stderr, code)
				}

				// A session by each name of what was said, and some elsewhere.
				for _, name := range []string{place, leads(place), filepath.Join(place, "new"), p.any()} {
					start(name)
				}

				start("/src/shop", p.any(), p.any())
				c.search("kumquat")

				stored := c.sql("SELECT name FROM session")
				listed := c.status().Excluded.Projects

				for id, directories := range sessions {
					out, explained := false, false

					for _, d := range directories {
						for _, s := range said {
							out = out || below(d, s) || below(leads(d), leads(s))
						}

						for _, l := range listed {
							explained = explained || below(d, l) || below(leads(d), l) || below(leads(d), leads(l))
						}
					}

					switch in := slices.Contains(stored, id); {
					case in && out:
						t.Errorf("%s in %v is read, and hep said it is left out: %v", id, directories, said)
					case !in && !explained:
						t.Errorf("%s in %v is not read, and status does not say so: %v", id, directories, listed)
					}
				}
			}
		})
	}
}
