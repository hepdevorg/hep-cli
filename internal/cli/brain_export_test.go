package cli_test

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	exportAccepted = "00000000-0000-7000-8000-0000000000a1"
	exportProposal = "00000000-0000-7000-8000-0000000000a2"
	exportNew      = "00000000-0000-7000-8000-0000000000a3"
)

func exportItem(id, state, title string) string {
	return fmt.Sprintf(`{"id":%q,"revision":1,"title":%q,"kind":"decision","state":%q,"rendered_body":"%s body\n"}`,
		id, title, state, title)
}

func exportEntry(name, id, state string) string {
	return fmt.Sprintf(`{"name":%q,"type":"item","id":%q,"state":%q}`, name, id, state)
}

// exportFixture serves /company/decisions with an accepted entry and its
// proposed change at a.md, one per page and in either order, and a new
// provisional entry alone at b.md. reads counts the item reads of a.md.
func exportFixture(t *testing.T, proposalFirst bool, reads *atomic.Int64) cli.Env {
	t.Helper()

	first, second := exportEntry("a.md", exportAccepted, "accepted"), exportEntry("a.md", exportProposal, "provisional")
	if proposalFirst {
		first, second = second, first
	}

	return brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/vault/company/":
			fmt.Fprint(w, `{"entries":[{"name":"decisions","type":"directory"}]}`)
		case "/v1/vault/company/decisions/":
			if r.URL.Query().Get("cursor") == "" {
				fmt.Fprintf(w, `{"entries":[%s],"next_cursor":"p2"}`, first)

				return
			}

			fmt.Fprintf(w, `{"entries":[%s,%s]}`, second, exportEntry("b.md", exportNew, "provisional"))
		case "/v1/vault/company/decisions/a.md":
			reads.Add(1)
			fmt.Fprint(w, exportItem(exportAccepted, "accepted", "In force"))
		case "/v1/vault/company/decisions/b.md":
			fmt.Fprint(w, exportItem(exportNew, "provisional", "New"))
		default:
			t.Errorf("unexpected export route: %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// Regression (#199): an accepted entry and its proposed change share a path,
// and every export of the scope failed as an unreadable answer.
func TestBrainExportKeepsTheEntryInForceOncePerPath(t *testing.T) {
	t.Parallel()

	for _, proposalFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("proposal first=%t", proposalFirst), func(t *testing.T) {
			t.Parallel()

			var reads atomic.Int64

			env := exportFixture(t, proposalFirst, &reads)

			out, stderr := brainExecute(t, env, "", exit.OK, "export", "--scope", "/company", "--format", "jsonl")
			if strings.Count(out, "\n") != 2 || strings.Count(out, exportAccepted) != 1 ||
				strings.Count(out, exportNew) != 1 || strings.Contains(out, exportProposal) || reads.Load() != 1 {
				t.Fatalf("jsonl = %q after %d reads of a.md", out, reads.Load())
			}

			if !strings.Contains(stderr, "Left out 1 proposed change") {
				t.Fatalf("stderr doesn't count the proposed change: %q", stderr)
			}

			for _, format := range []string{"obsidian", "adr"} {
				destination := filepath.Join(t.TempDir(), "export")

				out, stderr = brainExecute(t, env, "", exit.OK, "export", "--scope", "/company", "--format", format,
					"--output", destination)
				if !strings.Contains(out, "Exported 2 Brain items.") ||
					!strings.Contains(stderr, "Left out 1 proposed change") {
					t.Fatalf("%s = %q, %q", format, out, stderr)
				}

				data, err := os.ReadFile(filepath.Join(destination, "decisions", "a.md")) //nolint:gosec // test dir.
				if err != nil || !strings.Contains(string(data), "In force body") {
					t.Fatalf("%s a.md = %q (%v)", format, data, err)
				}
			}
		})
	}
}

// Regression (#199): a failed jsonl export had already written lines a script
// could take for a complete export, and its error named no cause.
func TestBrainExportFailureWritesNoPartialJSONL(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/v1/vault/company/":
			fmt.Fprintf(w, `{"entries":[%s,%s]}`, exportEntry("a.md", exportAccepted, "accepted"),
				exportEntry("b.md", exportNew, "accepted"))
		case "/v1/vault/company/a.md":
			fmt.Fprint(w, exportItem(exportAccepted, "accepted", "Fine"))
		case "/v1/vault/company/b.md":
			// Another entry than the listing named, in force: the vault changed.
			fmt.Fprint(w, exportItem(exportProposal, "accepted", "Changed"))
		default:
			t.Errorf("unexpected export route: %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	})

	out, stderr := brainExecute(t, env, "", exit.Failure, "export", "--scope", "/company", "--format", "jsonl")
	if out != "" || !strings.Contains(stderr, "/company/b.md") || !strings.Contains(stderr, "Nothing was exported") ||
		strings.Contains(stderr, "unreadable response") {
		t.Fatalf("failed export wrote %q and said %q", out, stderr)
	}
}

// A folder and an entry never share a name; that answer is refused by name.
func TestBrainExportRefusesAFolderAndAnEntrySharingAName(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path != "/v1/vault/company/" {
			t.Errorf("unexpected export route: %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)

			return
		}

		fmt.Fprintf(w, `{"entries":[{"name":"a.md","type":"directory"},%s]}`,
			exportEntry("a.md", exportAccepted, "accepted"))
	})

	out, stderr := brainExecute(t, env, "", exit.Failure, "export", "--scope", "/company", "--format", "jsonl")
	if out != "" || !strings.Contains(stderr, "/company/a.md as both a folder and an entry") {
		t.Fatalf("export = %q, %q", out, stderr)
	}
}

// Regression (#199): hep brain ls printed a path twice when a proposed change
// shares it with the entry in force.
func TestBrainListShowsEachPathOnce(t *testing.T) {
	t.Parallel()

	var reads atomic.Int64

	env := exportFixture(t, true, &reads)

	out, stderr := brainExecute(t, env, "", exit.OK, "ls", "/company/decisions/")
	if out != "a.md\nb.md\n" || !strings.Contains(stderr, "1 proposed change") {
		t.Fatalf("ls = %q, %q", out, stderr)
	}

	out, _ = brainExecute(t, env, "", exit.OK, "ls", "/company/decisions/", "--json")
	if strings.Count(out, `"name":"a.md"`) != 2 {
		t.Fatalf("ls --json must keep every entry: %s", out)
	}
}
