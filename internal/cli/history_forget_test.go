package cli_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// Regression: after forgetting a session, or deleting its file, its text, its
// indexed words or its vectors are still in the database or its log. The
// database is unencrypted here: encryption would hide them.
func TestHistoryDeletionLeavesNothingBehind(t *testing.T) {
	for name, remove := range map[string]func(c *chat, path string){
		"forget the session": func(c *chat, _ string) { c.ok(&struct{}{}, "forget", "--session", "s1", "--yes") },
		"forget the project": func(c *chat, _ string) { c.ok(&struct{}{}, "forget", "--project", "/src/secret", "--yes") },
		"delete the file": func(c *chat, path string) {
			if err := os.Remove(path); err != nil {
				c.t.Fatal(err)
			}

			if found := c.search("anything"); found.Refresh.Forgotten != 41 || found.Deletion {
				c.t.Fatalf("the search after = %+v", found.Refresh)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChat(t)
			c.plain = true

			lines := []string{header("s1", "/src/secret/app"), person("a1", "zqxvjk wants the kumquat ledger")}
			for i := range 40 {
				lines = append(
					lines,
					answered(fmt.Sprintf("b%d", i), strings.Repeat("the kumquat ledger moves to zqxvjk. ", 60)),
				)
			}

			path := c.transcript("s1", lines...)
			c.transcript("s2", header("s2", "/src/shop"), person("a9", "the teapot stays"))
			c.setup()

			vectors := c.sql("SELECT value FROM vector JOIN passage ON passage.id=passage WHERE text LIKE '%kumquat%'")
			if inside := c.inside(); len(vectors) < 41 || !strings.Contains(inside, "kumquat") ||
				!strings.Contains(inside, vectors[0]) {
				t.Fatalf("the fixture is not in the history: %d vectors", len(vectors))
			}

			remove(c, path)

			inside := c.inside()
			// "umquat" and "qxvjk": the word index stores what a word does not share with the one before it.
			for _, word := range []string{"umquat", "qxvjk", "ledger", "/src/secret/app\x00"} {
				if strings.Contains(inside, word) {
					t.Errorf("%q is still in the files", word)
				}
			}

			for _, vector := range vectors {
				if strings.Contains(inside, vector) {
					t.Error("a vector is still in the files")

					break
				}
			}

			if rows := c.sql("SELECT text FROM passage"); len(rows) != 1 || rows[0] != "the teapot stays" {
				t.Errorf("what is left = %q", rows)
			}

			if !slices.Equal(c.search("teapot").entries(), []string{"a9"}) ||
				len(c.sql("INSERT INTO word(word) VALUES('integrity-check')")) != 0 {
				t.Error("the rest no longer works")
			}
		})
	}
}

// Regression: a deletion is reported as done while another process still keeps
// the deleted text in the database's log.
func TestHistoryDeletionBlockedByAReader(t *testing.T) {
	c := newChat(t)
	c.plain = true
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.setup()

	reader := c.connect()

	stmt, _, err := reader.Prepare("SELECT text FROM passage")
	if err != nil || !stmt.Step() {
		t.Fatalf("read: %v, %v", err, stmt.Err())
	}

	stdout, stderr, code := c.run("", "forget", "--session", "s1", "--yes")
	if code != 6 || stdout != "" || !strings.Contains(stderr, "not finished") {
		t.Fatalf("forget beside a reader = %q, %q, %d; want blocked and unfinished", stdout, stderr, code)
	}

	if !strings.Contains(c.inside(), "kumquat") || !c.status().Purging {
		t.Fatal("the fixture does not block the deletion")
	}

	if err = errors.Join(stmt.Close(), reader.Close()); err != nil {
		t.Fatal(err)
	}

	if c.status().Purging || strings.Contains(c.inside(), "umquat") {
		t.Fatal("the next command did not finish the deletion")
	}
}

// Regression: a session forgotten while another command is computing its
// vectors gets them stored afterwards, with nothing left that would delete them.
func TestHistoryForgetDuringSetup(t *testing.T) {
	c := newChat(t)
	c.plain = true

	lines := []string{header("s1", "/src/shop")}
	for i := range 200 {
		lines = append(lines, person(fmt.Sprintf("a%d", i), fmt.Sprintf("kumquat %d", i)))
	}

	c.transcript("s1", lines...)

	forgotten := false
	c.stderr = writerFunc(func(p []byte) (int, error) {
		if !forgotten && bytes.Contains(p, []byte("Preparing the search by meaning…")) {
			forgotten, c.stderr = true, nil

			if _, stderr, code := c.run("", "forget", "--session", "s1", "--yes"); code != 0 {
				t.Errorf("forget during the setup = %q, %d", stderr, code)
			}
		}

		return len(p), nil
	})
	c.setup()

	if !forgotten {
		t.Fatal("the setup never reached the vectors")
	}

	if rows := c.sql("SELECT passage FROM vector UNION ALL SELECT passage FROM pending"); len(rows) != 0 {
		t.Fatalf("%d vectors of the forgotten session are stored", len(rows))
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
