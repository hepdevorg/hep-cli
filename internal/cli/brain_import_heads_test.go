package cli_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const importedID = "00000000-0000-7000-8000-000000000002"

// importingBrain is a Brain with one entry, /me/learnings/note.md, that every
// import writes. It refuses one that doesn't state the entry's current head.
type importingBrain struct {
	t        *testing.T
	revision int
	state    string
	seen     []string
}

func (b *importingBrain) head() string {
	return base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "entry %d", b.revision))
}

func (b *importingBrain) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		Seen []string `json:"seen"`
	}
	if err := sonic.ConfigDefault.NewDecoder(r.Body).Decode(&payload); err != nil {
		b.t.Error(err)
	}

	b.seen = payload.Seen

	if b.revision > 0 && !slices.Contains(payload.Seen, b.head()) {
		status, code := http.StatusConflict, "stale_revision"
		if len(payload.Seen) == 0 {
			status, code = http.StatusPreconditionRequired, "revision_required"
		}

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"code":%q,"detail":"SERVER TEXT","changes":[{"item_id":%q,"path":"/me/learnings/note.md",`+
			`"revision":%d,"state":%q},{"item_id":"x","path":"bad\u001b path"}]}`, code, importedID, b.revision, b.state)

		return
	}

	b.revision++

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"id":"00000000-0000-7000-8000-000000000001","created":1,"entries":[{"file":0,"id":%q,"head":%q}]}`,
		importedID, b.head())
}

// Regression: an import said nothing about the version it replaced, so of two
// machines that imported different versions of a note the later one won unseen.
func TestBrainImportStatesTheVersionItReplaces(t *testing.T) {
	brain := &importingBrain{t: t, state: "accepted"}
	here := brainFixture(t, brain.ServeHTTP)
	elsewhere := here
	elsewhere.AccountHome = t.TempDir()

	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "notes"), 0o700); err != nil {
		t.Fatal(err)
	}

	mapping := writeBrainTransferFixture(t, t.TempDir(), "map.yaml",
		"mappings:\n- directory: notes\n  scope: /teams/payments\n")
	text := 0
	run := func(env cli.Env, want exit.Code, flags ...string) string {
		t.Helper()

		text++
		writeBrainTransferFixture(t, root, "notes/note.md", fmt.Sprintf("# Note\n\nVersion %d.\n", text))

		out, stderr := brainExecute(t, env, "", want,
			append([]string{"import", "obsidian", root, "--map", mapping}, flags...)...)

		return out + stderr
	}

	run(here, exit.OK)
	run(here, exit.OK) // It replaces what this machine imported last.

	refused := run(elsewhere, exit.Conflict)
	for _, want := range []string{
		"Nothing was imported", "hep brain show /me/learnings/note.md", "--if-match", "and 1 more",
	} {
		if !strings.Contains(refused, want) {
			t.Errorf("the refusal doesn't say %q: %s", want, refused)
		}
	}

	if strings.Contains(refused, "SERVER TEXT") || strings.Contains(refused, "\x1b") || brain.revision != 2 {
		t.Fatalf("revision %d: %s", brain.revision, refused)
	}

	run(elsewhere, exit.OK, "--if-match", `"`+brain.head()+`"`)

	// What this machine knew is out of date now.
	brain.state = "retired"
	if refused = run(here, exit.Conflict); !strings.Contains(refused, "changed since") ||
		!strings.Contains(refused, "hep brain show "+importedID) || brain.revision != 3 {
		t.Fatalf("revision %d: %s", brain.revision, refused)
	}

	run(here, exit.OK, "--if-match", brain.head())
	run(here, exit.OK)

	if len(brain.seen) != 1 {
		t.Errorf("hep states %d versions of one entry", len(brain.seen))
	}

	run(here, exit.Usage, "--if-match", "two words")

	// Without its notes hep asks again rather than guess.
	if err := os.RemoveAll(filepath.Join(here.AccountHome, ".local", "state", "hep", "brain")); err != nil {
		t.Fatal(err)
	}

	run(here, exit.Conflict)
}

func TestBrainImportGoesOnWhenItCannotNoteItsVersions(t *testing.T) {
	brain := &importingBrain{t: t, state: "accepted"}
	env := brainFixture(t, brain.ServeHTTP)
	root := t.TempDir()
	mapping := writeBrainTransferFixture(
		t,
		t.TempDir(),
		"map.yaml",
		"mappings:\n- directory: .\n  scope: /teams/payments\n",
	)

	writeBrainTransferFixture(t, root, "note.md", "# Note\n")

	if err := os.MkdirAll(filepath.Join(env.AccountHome, ".local", "state", "hep"), 0o700); err != nil {
		t.Fatal(err)
	}

	writeBrainTransferFixture(t, filepath.Join(env.AccountHome, ".local", "state", "hep"), "brain", "in the way")

	out, stderr := brainExecute(t, env, "", exit.OK, "import", "obsidian", root, "--map", mapping)
	if !strings.Contains(out, "1 created") || !strings.Contains(stderr, "couldn't note which versions") {
		t.Fatalf("%s\n%s", out, stderr)
	}
}

// Regression: two vaults with one name shared their notes, so either replaced
// what the other had imported without asking.
func TestBrainImportsOfTwoVaultsWithOneNameStayApart(t *testing.T) {
	brain := &importingBrain{t: t, state: "accepted"}
	env := brainFixture(t, brain.ServeHTTP)
	mapping := writeBrainTransferFixture(
		t,
		t.TempDir(),
		"map.yaml",
		"mappings:\n- directory: .\n  scope: /teams/payments\n",
	)

	for at, want := range []exit.Code{exit.OK, exit.Conflict} {
		vault := filepath.Join(t.TempDir(), "notes")
		if err := os.Mkdir(vault, 0o700); err != nil {
			t.Fatal(err)
		}

		writeBrainTransferFixture(t, vault, "note.md", fmt.Sprintf("# Note\n\nVault %d.\n", at))
		brainExecute(t, env, "", want, "import", "obsidian", vault, "--map", mapping)
	}
}
