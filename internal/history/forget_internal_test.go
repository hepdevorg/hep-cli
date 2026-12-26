package history

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
)

func testStore(t *testing.T, dir string) *Store {
	t.Helper()

	s, err := Open(t.Context(), dir, nil)
	if errors.Is(err, ErrNotSetUp) {
		s, err = Create(t.Context(), dir, nil, nil, &Excluded{})
	}

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	return s
}

// world is random sessions, in random directories, some reached by a symlink,
// some forks of others. Every message has a word of its own.
type world struct {
	t        *testing.T
	r        *rand.Rand
	root     string
	sessions map[string]*worldSession
	places   []string
	next     int
}

type worldSession struct {
	directories []string
	// lines are its entries, words the word each has.
	lines, words []string
}

func newWorld(t *testing.T, seed uint64) *world {
	t.Helper()

	//nolint:gosec // G404: repeatable test values.
	w := &world{t: t, r: rand.New(rand.NewPCG(seed, 9)), root: t.TempDir(), sessions: map[string]*worldSession{}}

	for _, name := range []string{"p0", "p1", "p2", "p0/deep"} {
		w.must(os.MkdirAll(filepath.Join(w.root, name), 0o700))
		w.places = append(w.places, filepath.Join(w.root, name))
	}

	// p10 begins like p1 and is another project; it does not exist on the disk.
	w.places = append(w.places, filepath.Join(w.root, "p10"))

	for link, target := range map[string]string{"to-p1": "p1", "to-deep": "p0/deep"} {
		w.must(os.Symlink(filepath.Join(w.root, target), filepath.Join(w.root, link)))
		w.places = append(w.places, filepath.Join(w.root, link))
	}

	return w
}

func (w *world) must(err error) {
	w.t.Helper()

	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) place() string { return w.places[w.r.IntN(len(w.places))] }

// wordOf is the word of the n-th message: none is a part of another, and few
// begin alike, so that the word index has them whole.
func wordOf(n int) string {
	return string(
		rune('a'+n%26),
	) + strings.Map(
		func(d rune) rune { return d - '0' + 'k' },
		fmt.Sprintf("%04d", n),
	) + "qzx"
}

func (w *world) say(s *worldSession) {
	w.next++

	word := wordOf(w.next)
	s.words = append(s.words, word)
	s.lines = append(
		s.lines,
		fmt.Sprintf(`{"type":"message","id":"e%d","timestamp":%q,"message":{"role":"user","content":[],`+
			`"richText":["we chose %s for it"],"attribution":"user"}}`, w.next,
			time.Date(2026, 1, 1, 0, 0, w.next, 0, time.UTC).Format(time.RFC3339), word),
	)
}

// change makes, continues, forks, moves or deletes a random session.
func (w *world) change() {
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range w.sessions {
			if !yield(name) {
				return
			}
		}
	})

	action := w.r.IntN(6)
	if len(names) < 3 {
		action = 0
	}

	w.next++
	fresh := fmt.Sprintf("s%04d", w.next)

	switch action {
	case 0, 1:
		s := &worldSession{directories: []string{w.place()}}
		for range w.r.IntN(3) {
			s.directories = append(s.directories, w.place())
		}

		for range w.r.IntN(4) {
			w.say(s)
		}

		w.sessions[fresh] = s
	case 2:
		w.say(w.sessions[names[w.r.IntN(len(names))]])
	case 3:
		from := w.sessions[names[w.r.IntN(len(names))]]
		n := w.r.IntN(len(from.lines) + 1)
		w.sessions[fresh] = &worldSession{
			directories: slices.Clone(
				from.directories,
			),
			lines: slices.Clone(from.lines[:n]),
			words: slices.Clone(from.words[:n]),
		}
	case 4:
		s := w.sessions[names[w.r.IntN(len(names))]]
		s.directories = append(s.directories, w.place())
	case 5:
		delete(w.sessions, names[w.r.IntN(len(names))])
	}
}

// write puts the sessions on the disk as omp would.
func (w *world) write() string {
	sessions := filepath.Join(w.root, "sessions")
	w.must(os.RemoveAll(sessions))
	w.must(os.MkdirAll(filepath.Join(sessions, "-x"), 0o700))

	for name, s := range w.sessions {
		more := `"` + strings.Join(s.directories[1:], `","`) + `"`
		if len(s.directories) == 1 {
			more = ""
		}

		var body strings.Builder

		fmt.Fprintf(
			&body,
			`{"type":"session","id":%q,"cwd":%q,"additionalDirectories":[%s]}`+"\n",
			name,
			s.directories[0],
			more,
		)

		for _, line := range s.lines {
			body.WriteString(line + "\n")
		}

		w.must(os.WriteFile(filepath.Join(sessions, "-x", name+".jsonl"), []byte(body.String()), 0o600))
	}

	return sessions
}

// leftOut is the test's own idea of a session that is left out: by its name, or
// because one of its directories, or where it leads, is in one of the projects,
// or where that leads.
func (s *worldSession) leftOut(name string, excluded *Excluded) bool {
	resolve := func(path string) string {
		if target, err := filepath.EvalSymlinks(path); err == nil {
			return target
		}

		return path
	}

	for _, d := range s.directories {
		for _, p := range excluded.Projects {
			for _, pair := range [][2]string{{d, p}, {resolve(d), p}, {d, resolve(p)}, {resolve(d), resolve(p)}} {
				if rel, err := filepath.Rel(
					pair[1],
					pair[0],
				); err == nil && rel != ".." &&
					!strings.HasPrefix(rel, "../") {
					return true
				}
			}
		}
	}

	return slices.Contains(excluded.Sessions, name)
}

// Regression: whatever the order of new, continued, forked, widened, deleted and
// forgotten sessions, the history has exactly what is not left out: no word,
// vector or directory of the rest is in its files, unencrypted, or in its tables.
func TestDeletionProperty(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()

			w := newWorld(t, seed)
			dir := filepath.Join(t.TempDir(), "history")
			s := testStore(t, dir)
			excluded := &Excluded{}

			for range 25 {
				for range 1 + w.r.IntN(4) {
					w.change()
				}

				sessions := w.write()

				// Sometimes the person forgets something before it is read.
				if w.r.IntN(3) == 0 {
					w.forget(s, excluded, sessions)
				}

				w.read(s, sessions)
				w.check(s, dir, excluded)

				if w.r.IntN(3) == 0 {
					w.forget(s, excluded, sessions)
					w.check(s, dir, excluded)
				}
			}
		})
	}
}

func (w *world) read(s *Store, sessions string) {
	w.t.Helper()

	_, err := s.Read(context.Background(), Source{Sessions: sessions}, time.Time{})
	w.must(err)

	// A vector that says whose it is, in place of the model's.
	var ids []int64

	w.must(s.run("SELECT passage FROM pending", func(row *sqlite3.Stmt) error {
		ids = append(ids, row.ColumnInt64(0))

		return nil
	}))

	for _, id := range ids {
		w.must(
			s.run(
				"INSERT INTO vector SELECT id, CAST('vec' || text || 'tor' AS BLOB) FROM passage WHERE id=?",
				nil,
				id,
			),
		)
	}

	w.must(s.run("DELETE FROM pending", nil))
	w.must(s.Purge())
}

func (w *world) forget(s *Store, excluded *Excluded, sessions string) {
	w.t.Helper()

	there, err := Survey(sessions)
	w.must(err)

	left := &Excluded{Projects: []string{w.place()}}
	if w.r.IntN(2) == 0 && len(there) > 0 {
		left = &Excluded{Sessions: []string{there[w.r.IntN(len(there))].ID}}
	}

	done, err := s.Forget(left, there)
	if errors.Is(err, ErrNothing) {
		return // nothing matched, so nothing is recorded
	}

	w.must(err)

	if done.Sessions+done.Unread == 0 {
		w.t.Error("a forget that matched nothing succeeded")
	}

	excluded.Projects = append(excluded.Projects, left.Projects...)
	excluded.Sessions = append(excluded.Sessions, left.Sessions...)

	w.must(s.Purge())
}

func (w *world) check(s *Store, dir string, excluded *Excluded) {
	w.t.Helper()

	kept := map[string]bool{}
	names := map[string]bool{}

	for name, session := range w.sessions {
		if !session.leftOut(name, excluded) {
			names[name] = true

			for _, word := range session.words {
				kept[word] = true
			}
		}
	}

	var files strings.Builder

	for _, suffix := range []string{"", "-wal"} {
		body, err := os.ReadFile(filepath.Join(dir, databaseName+suffix)) //nolint:gosec // G304: the test's own files.
		w.must(err)
		files.Write(body)
	}

	stored := map[string]bool{}

	w.must(
		s.run(
			"SELECT p.text, coalesce(CAST(v.value AS TEXT),'') FROM passage p LEFT JOIN vector v ON v.passage=p.id",
			func(row *sqlite3.Stmt) error {
				word := strings.Fields(row.ColumnText(0))[2]
				stored[word] = true

				if row.ColumnText(1) != "vec"+row.ColumnText(0)+"tor" {
					w.t.Errorf("%s has the vector %q", word, row.ColumnText(1))
				}

				return nil
			},
		),
	)

	inside := files.String()

	for i := range w.next + 1 {
		word := wordOf(i)
		if !kept[word] && (stored[word] || strings.Contains(inside, word)) {
			w.t.Errorf("%s is still there", word)
		}

		if kept[word] && !stored[word] {
			w.t.Errorf("%s is missing", word)
		}
	}

	sessions, err := s.sessions()
	w.must(err)

	for i := range sessions {
		if !names[sessions[i].name] {
			w.t.Errorf("session %s is still there", sessions[i].name)
		}
	}

	orphans, err := s.number(`SELECT (SELECT count(*) FROM vector WHERE passage NOT IN (SELECT id FROM passage)) +
		(SELECT count(*) FROM pending) + (SELECT count(*) FROM place WHERE session NOT IN (SELECT id FROM session))`)
	w.must(err)

	if orphans != 0 {
		w.t.Errorf("%d rows of nothing are left", orphans)
	}

	w.must(s.run("INSERT INTO word(word, rank) VALUES('integrity-check', 1)", nil))
}

// Regression: a session deleted without a message leaves its name and directory
// in the files, and says the deletion is done.
func TestAnEmptySessionLeavesNoName(t *testing.T) {
	w := newWorld(t, 1)
	dir := filepath.Join(t.TempDir(), "history")
	s := testStore(t, dir)

	w.sessions["quixotic"] = &worldSession{directories: []string{"/src/zanzibar"}}
	w.read(s, w.write())

	delete(w.sessions, "quixotic")
	w.read(s, w.write())

	for _, suffix := range []string{"", "-wal"} {
		body, err := os.ReadFile(filepath.Join(dir, databaseName+suffix)) //nolint:gosec // G304: the test's own files.
		w.must(err)

		if strings.Contains(string(body), "quixotic") || strings.Contains(string(body), "zanzibar") {
			t.Errorf("the name is still in the file%s", suffix)
		}
	}
}

// Regression: a session another hep forgets between a search's ranking and its
// reading of the passages makes the search fail.
func TestSearchBesideForget(t *testing.T) {
	w := newWorld(t, 2)
	dir := filepath.Join(t.TempDir(), "history")
	mine, other := testStore(t, dir), testStore(t, dir)

	session := &worldSession{directories: []string{"/src/shop"}}
	w.say(session)
	w.sessions["s1"] = session
	w.read(mine, w.write())

	err := mine.snapshot(func() error {
		n, err := mine.number("SELECT id FROM passage")
		if err != nil {
			return err
		}

		if _, err = other.Forget(&Excluded{Sessions: []string{"s1"}}, nil); err != nil {
			return err
		}

		_, _, err = mine.passage(n)

		return err
	})
	if err != nil {
		t.Fatalf("a passage that was there at the start: %v", err)
	}

	if hits, err := mine.Search("chose", nil); err != nil || len(hits) != 0 {
		t.Fatalf("a search after it = %v, %v", hits, err)
	}
}

// Regression: a quote's sentence stops at a line break within it, so that a
// "not" on the line before is not shown.
func TestSentenceAroundAQuote(t *testing.T) {
	for _, c := range []struct {
		text, quote, sentence string
		part                  bool
	}{
		{"One. We do not\nkeep it here. Two.", "keep it here", "We do not\nkeep it here.", true},
		{"Never do this:\n\nkeep it here", "keep it here", "keep it here", false},
		{"- do not\n- keep it", "keep it", "keep it", false},
		{"keep it. Do not keep it. Ok", "keep it", "keep it.", false},
		{"Don't keep it, and don't keep it", "keep it", "Don't keep it, and don't keep it", true},
		{"No. Keep it! Ok?", "Keep it! Ok?", "Keep it! Ok?", false},
		{"see v1.2 of it now", "2 of it", "see v1.2 of it now", true},
		{"não é 🚀 bom", "é 🚀", "não é 🚀 bom", true},
		{
			strings.Repeat("a ", 2000) + "keep it" + strings.Repeat(" é", 2000), "keep it",
			"…" + strings.Repeat("a ", contextLength/2) + "keep it" + strings.Repeat(" é", contextLength/2) + "…", true,
		},
	} {
		if sentence, part := around(c.text, c.quote); sentence != c.sentence || part != c.part {
			t.Errorf("around(%q, %q) = %q, %t; want %q, %t", c.text, c.quote, sentence, part, c.sentence, c.part)
		}
	}
}

// Regression: a message with hundreds of passages near the question uses up the
// ranking by meaning; or a long question loses the words at the end of the
// alphabet; or signs the index has are not looked for.
func TestRankingsHoldMessages(t *testing.T) {
	w := newWorld(t, 3)
	s := testStore(t, filepath.Join(t.TempDir(), "history"))

	session := &worldSession{directories: []string{"/src/shop"}}
	for range 40 {
		w.say(session)
	}

	w.sessions["s1"] = session
	w.read(s, w.write())

	near, far := make([]int8, 32), make([]int8, 32)
	near[0], far[0], far[1] = 127, 90, 90

	blob := func(v []int8) []byte {
		b := make([]byte, len(v))
		for i := range v {
			b[i] = byte(v[i]) //nolint:gosec // G115: the bits are what counts.
		}

		return b
	}

	w.must(s.run("UPDATE vector SET value=?", nil, blob(far)))

	first, err := s.number("SELECT min(id) FROM turn")
	w.must(err)

	for i := range 500 {
		w.must(s.run("INSERT INTO passage(turn, question, text, start) VALUES(?, '', 'more', ?)", nil, first, i+1))
		w.must(s.run("INSERT INTO vector VALUES(last_insert_rowid(), ?)", nil, blob(near)))
	}

	vector := make([]float32, 32)
	vector[0] = 1

	found, err := s.byMeaning(vector)
	w.must(err)

	if len(found.list) != MaxHits || found.list[0].text != "more" {
		t.Errorf("the ranking by meaning has %d messages; want %d, the long one first", len(found.list), MaxHits)
	}

	var question strings.Builder

	question.WriteString(session.words[25]) // it begins with a z

	for i := range 80 {
		fmt.Fprintf(&question, " a%c%c", 'a'+i%26, 'a'+i/26)
	}

	if found, err = s.byWords(question.String()); err != nil || len(found.list) != 1 {
		t.Errorf("the first word of a long question finds %d messages, %v; want 1", len(found.list), err)
	}

	if got := words("x² ½ of Ⅷ, of 2"); !slices.Equal(got, []string{"x²", "½", "of", "ⅷ", "2"}) {
		t.Errorf("words = %q", got)
	}
}
