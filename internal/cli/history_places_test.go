package cli_test

import (
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/text/unicode/norm"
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
		c.configure("exclude_projects:\n  - " + unclear + "\n")

		_, stderr, code := c.run("", "search", "kumquat")
		if code != 6 || !strings.Contains(stderr, "can't tell where that directory leads") ||
			!strings.Contains(stderr, "reads nothing until") || c.status().Started {
			t.Errorf("a search with %s left out = %q, %d; want it refused", filepath.Base(unclear), stderr, code)
		}
	}

	c.configure("")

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

// foldingDisk is a disk that takes names in other case, or with accents written
// another way, for the same, as macOS's does. Below root the real one is looked up
// in that way.
type foldingDisk struct {
	root string
	// accents is whether it ignores how those are written; Windows's doesn't.
	accents bool
}

func (d foldingDisk) fold(name string) string {
	if d.accents {
		name = norm.NFC.String(name)
	}

	return strings.ToLower(name)
}

// real is name as the real disk has it, as far as it exists.
func (d foldingDisk) real(name string) string {
	rel, err := filepath.Rel(d.root, name)
	if err != nil || !below(name, d.root) || rel == "." {
		return name
	}

	path := d.root

	for _, part := range strings.Split(rel, "/") {
		entries, _ := os.ReadDir(path) //nolint:errcheck // What is not there has no other name.
		for _, entry := range entries {
			if d.fold(entry.Name()) == d.fold(part) {
				part = entry.Name()

				break
			}
		}

		path = filepath.Join(path, part)
	}

	return path
}

func (d foldingDisk) Stat(name string) (fs.FileInfo, error)      { return os.Stat(d.real(name)) }
func (d foldingDisk) Lstat(name string) (fs.FileInfo, error)     { return os.Lstat(d.real(name)) }
func (d foldingDisk) Readlink(name string) (string, error)       { return os.Readlink(d.real(name)) }
func (d foldingDisk) ReadDir(name string) ([]fs.DirEntry, error) { return os.ReadDir(d.real(name)) }

// respell writes each part of a path below root in another way at random.
func (d foldingDisk) respell(r *rand.Rand, path string) string {
	if !below(path, d.root) {
		return path
	}

	parts := strings.Split(strings.TrimPrefix(path, d.root), "/")
	for i, part := range parts {
		switch r.IntN(4) {
		case 0:
			parts[i] = strings.ToUpper(part)
		case 1:
			if d.accents {
				parts[i] = norm.NFD.String(part)
			}
		case 2:
			parts[i] = norm.NFC.String(part)
		}
	}

	return d.root + strings.Join(parts, "/")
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
		directory := filepath.Join(directories[r.IntN(len(directories))], "dé"+strconv.Itoa(i))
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
	for seed := range uint64(16) {
		// Every other disk ignores case and how accents are written.
		folding := seed%2 == 1

		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()

			c := newChat(t)
			c.plain = true

			root := foldingRoot(t)
			spell := func(path string) string { return path }
			actual := spell

			if folding {
				disk := foldingDisk{root, os.Getenv(foldingDir) == ""} //nolint:forbidigo // the test's own switch.
				if disk.accents {
					c.disk = disk
				}

				r := rand.New(rand.NewPCG(seed, 11)) //nolint:gosec // G404: repeatable test values.
				spell = func(path string) string { return disk.respell(r, path) }
				actual = disk.real
			}

			var err error

			p := newPlaces(t, rand.New(rand.NewPCG(seed, 7)), root) //nolint:gosec // G404: repeatable test values.
			sessions := map[string][]string{}
			start := func(directories ...string) {
				id := fmt.Sprintf("s%03d", len(sessions))

				for i := range directories {
					directories[i] = spell(directories[i])
				}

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
					place = spell(place)
					said, args = append(said, place), append(args, "--exclude-project", place)
				}
			}

			c.setup(args...)

			for range 5 {
				place := spell(p.any())

				_, stderr, code := c.run("", "forget", "--project", place, "--yes")
				if _, err = os.Stat(actual(place)); code == 0 {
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
				for _, name := range []string{place, leads(actual(place)), filepath.Join(place, "new"), p.any()} {
					start(name)
				}

				start("/src/shop", p.any(), p.any())
				c.search("kumquat")

				stored := c.sql("SELECT name FROM session")
				listed := c.status().Excluded.Projects

				for id, directories := range sessions {
					out, explained := false, false

					for _, d := range directories {
						d = actual(d)

						for _, s := range said {
							s = actual(s)
							out = out || below(d, s) || below(leads(d), leads(s))
						}

						for _, l := range listed {
							l = actual(l)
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

// foldingDir names a directory on a disk that ignores case, for these tests on a
// system whose own disk doesn't; without it such a disk is simulated:
//
//	HEP_TEST_FOLDING_DIR=/mnt/c/Users/Public go test ./internal/cli -run 'Spelling|LeftOut'
const foldingDir = "HEP_TEST_FOLDING_DIR"

// Regression: setup and forget take a project written in other case, say that it
// is left out, and a search reads it.
func TestHistoryLeavesOutAnotherSpelling(t *testing.T) {
	root := foldingRoot(t)

	early, later := filepath.Join(root, "Ação"), filepath.Join(root, "Later")
	if err := errors.Join(os.Mkdir(early, 0o700), os.Mkdir(later, 0o700)); err != nil {
		t.Fatal(err)
	}

	c := newChat(t)

	typed := "AÇÃO"

	if _, err := os.Stat(filepath.Join(root, "later")); err != nil {
		c.disk = foldingDisk{root, true}
		typed = norm.NFD.String(typed)
	}

	c.transcript("s1", header("s1", "/src/shop"), person("a1", "shop kumquat"))
	c.setup("--exclude-project", filepath.Join(root, typed))

	if stdout, _, code := c.run("", "forget", "--project", filepath.Join(root, "LATER"), "--yes"); code != 0 ||
		!strings.Contains(stdout, later) {
		t.Fatalf("leaving out in other case = %q, %d; want it, by the disk's spelling", stdout, code)
	}

	if got := c.status().Excluded.Projects; !slices.Equal(got, []string{early, later}) {
		t.Fatalf("status lists %v; want what the disk has", got)
	}

	c.transcript("s2", header("s2", early), person("a2", "early kumquat"))
	c.transcript("s3", header("s3", filepath.Join(root, "lATER", "app")), person("a3", "later kumquat"))

	// Deleted, the disk can't tell any more that both names are one.
	for range 2 {
		if got := c.search("kumquat").entries(); !slices.Equal(got, []string{"a1"}) {
			t.Fatalf("a search lists %v", got)
		}

		if err := errors.Join(os.RemoveAll(early), os.RemoveAll(later)); err != nil {
			t.Fatal(err)
		}
	}

	// Nothing can tell what this was, so nothing is claimed.
	if stdout, _, code := c.run(
		"",
		"forget",
		"--project",
		filepath.Join(root, "Later2"),
		"--yes",
	); code != 3 ||
		stdout != "" {
		t.Errorf("leaving out a directory that is gone = %q, %d; want it refused", stdout, code)
	}

	if stdout, _, code := c.run(
		"",
		"forget",
		"--project",
		filepath.Join(root, "LATER"),
		"--yes",
	); code != 3 ||
		stdout != "" {
		t.Errorf("leaving out another spelling of what is gone = %q, %d; want it refused", stdout, code)
	}
}

// foldingRoot is an empty directory, below foldingDir when that is set.
func foldingRoot(t *testing.T) string {
	t.Helper()

	in := os.Getenv(foldingDir) //nolint:forbidigo // the test's own switch.
	if in == "" {
		in = t.TempDir()
	}

	root, err := os.MkdirTemp(in, "hep-history-")
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		//nolint:gosec // G703: the test's own directory.
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})

	return root
}

// Regression: off and on forget how else a session wrote a project that is left out,
// and a deleted directory can't tell any more that it is the same.
func TestHistoryOffKeepsOtherSpellings(t *testing.T) {
	for name, away := range map[string]bool{"with the key": false, "without the key": true} {
		t.Run(name, func(t *testing.T) {
			root := foldingRoot(t)
			c := newChat(t)
			c.disk = foldingDisk{root, true}
			c.keyring = brokenRing{}
			c.transcript("s1", header("s1", "/src/shop"), person("a1", "shop kumquat"))

			if err := os.Mkdir(filepath.Join(root, "Client"), 0o700); err != nil {
				t.Fatal(err)
			}

			c.setup("--exclude-project", filepath.Join(root, "Client"))
			c.transcript("s2", header("s2", filepath.Join(root, "CLIENT")), person("a2", "client kumquat"))
			c.search("kumquat")

			keys := filepath.Join(c.home, ".config", "hep", "credentials")
			if err := os.Remove(filepath.Join(root, "Client")); err != nil {
				t.Fatal(err)
			}

			if away {
				if err := os.Rename(keys, keys+".away"); err != nil {
					t.Fatal(err)
				}
			}

			c.run("", "off", "--yes")
			c.run("y\n", "on")

			if found := c.search("kumquat"); !slices.Equal(found.entries(), []string{"a1"}) {
				t.Errorf("after off and on a search lists %v", found.entries())
			}
		})
	}
}
