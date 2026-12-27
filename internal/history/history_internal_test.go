package history

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Regression: a session another hep forgets after this one listed the
// transcripts, and before it reads them, comes back.
func TestForgottenAfterListing(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "sessions")
	if err := os.MkdirAll(filepath.Join(sessions, "-src"), 0o700); err != nil {
		t.Fatal(err)
	}

	body := `{"type":"session","id":"s1","cwd":"/src/shop"}` + "\n" + `{"type":"message","id":"a1",` +
		`"timestamp":"2026-01-02T03:00:00Z","message":{"role":"user","content":"kumquat","attribution":"user"}}` + "\n"
	if err := os.WriteFile(filepath.Join(sessions, "-src", "s1.jsonl"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Create(t.Context(), filepath.Join(t.TempDir(), "history"), nil, &Excluded{})
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()

	files, err := transcripts(testSource(sessions))
	if err != nil || len(files) != 1 {
		t.Fatalf("transcripts = %v, %v", files, err)
	}

	if _, err = s.Forget(
		&Excluded{Disk: OSDisk{}, Sessions: []string{"s1"}},
		[]Session{{ID: "s1", Source: "omp/default"}},
	); err != nil {
		t.Fatal(err)
	}

	var done Progress
	if err = s.readTranscript(t.Context(), files[0], time.Time{}, &done); err != nil || done.Added != 0 {
		t.Fatalf("a forgotten session added %d messages, %v", done.Added, err)
	}

	if n, err := s.number("SELECT count(*) FROM session"); err != nil || n != 0 {
		t.Fatalf("the session is back: %d, %v", n, err)
	}
}

// Regression: a passage's border cuts a character in two or loses text, so
// that a quote across it is no longer letter for letter, or the splitting of a
// text without spaces never ends.
func TestSplitCoversTheText(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: repeatable test values.

	for range 300 {
		var b strings.Builder
		for range r.IntN(5000) {
			b.WriteString([]string{"a", "é", "漢", "🚀", " ", "\n", "bc"}[r.IntN(5+r.IntN(3))])
		}

		text := b.String()
		end := 0

		for i, at := range split(text) {
			part := text[at.start:at.end]
			if at.start > end || i > 0 && at.end <= end || !utf8.ValidString(part) ||
				utf8.RuneCountInString(part) > passageLength {
				t.Fatalf("passage %d is %d to %d after one that ends at %d", i, at.start, at.end, end)
			}

			end = at.end
		}

		if end != len(text) {
			t.Fatalf("the passages end at %d of %d", end, len(text))
		}
	}
}

func testSource(sessions string) Source { return Source{ID: "omp/default", Sessions: sessions} }
