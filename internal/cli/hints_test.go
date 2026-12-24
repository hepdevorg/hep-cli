package cli_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// A command hep suggests runs where this one ran: it carries the
// environment and the --workspace given, where it takes them, in errors,
// their JSON and in output alike.
func TestHintsCarryEnvironmentAndWorkspace(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("an invalid request reached Brain") })

	_, stderr := brainExecute(t, env, `{}`, exit.Usage, "give-evidence", "--stdin", "--workspace", acmeWorkspace)
	if !strings.Contains(stderr, "`hep brain give-evidence --help --env qa --workspace "+acmeWorkspace+"`") {
		t.Errorf("error hint = %s", stderr)
	}

	_, stderr = brainExecute(t, env, `{}`, exit.Usage, "give-evidence", "--stdin", "--json")
	if !strings.Contains(stderr, "`hep brain give-evidence --help --env qa`") {
		t.Errorf("JSON error hint = %s", stderr)
	}

	// Text output suggests commands the same way.
	d := newLevelFixture(t)
	setString(&d.queue, dreamSeveralQueue)

	out, stderr, code := d.run("", "brain", "dream-queue", "--workspace", acmeWorkspace)
	if code != 0 || !strings.Contains(out, "A run is in progress here: `hep brain dream-series "+dreamSeriesID+
		" --env qa --workspace "+acmeWorkspace+"`") {
		t.Errorf("output hint = %d: %s%s", code, out, stderr)
	}
}

// Main's QA check: a document Brain refuses names the field it is about, as
// a name only; Brain's own words and anything that isn't a plain name stay
// out.
func TestBrainRefusalNamesTheField(t *testing.T) {
	t.Parallel()

	env := brainFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"code":"invalid_item","detail":"The document is not a valid item.","problems":[`+
			`{"field":"enforcement","message":"required, ask \u001b[31mhere"},{"field":"x\u001b[31m","message":"no"}]}`)
	})

	_, stderr := brainExecute(t, env, "---\ntitle: Note\n---\nText.\n", exit.Usage, "write", "/me/learnings/note.md")
	if !strings.Contains(stderr, "check its frontmatter and path; Brain names enforcement\n") ||
		strings.Contains(
			stderr,
			"required",
		) || strings.Contains(stderr, "x\x1b") || strings.Contains(stderr, "x\\x1b") {
		t.Errorf("refusal = %s", stderr)
	}
}
