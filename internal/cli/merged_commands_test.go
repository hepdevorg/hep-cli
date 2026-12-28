package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// The commands merged into others are gone, without an alias: an old form is a
// usage error that asks nothing of hepos, so a script that still has one stops
// there instead of doing something else.
func TestMergedCommandsAreGone(t *testing.T) {
	t.Parallel()

	const id = "00000000-0000-7000-8000-000000000001"

	for _, line := range []string{
		"subagent", "subagent list", "subagent add reviewer --yes", "subagent update --yes",
		"subagent remove reviewer --yes", "registry", "registry publish --file -",
		"brain context", "brain context --query expiry", "brain cat /me/learnings/note.md",
		"brain attest --stdin", "brain challenge --stdin", "brain resolve-objection --stdin",
		"brain give-evidence --stdin", "brain proposals list", "brain proposals show " + id,
		"brain scope tree", "brain scope show /company", "brain related " + id, "brain related --stdin",
		"brain import obsidian . --map map.yaml", "brain import repo . --map map.yaml",
		"brain import adr . --dir docs --scope /company",
		"brain promote " + id + " --to /company --stdin", "brain decision new", "brain decision new --scope /me",
		"todo ready", "todo ready --limit 5", "todo search", "todo search words",
		"publish get demo/index.html", "publish search words", "publish open demo",
	} {
		stdout, stderr, code := run(t, strings.Fields(line)...)
		if code != int(exit.Usage) || stdout != "" || !strings.HasPrefix(stderr, "hep: ") {
			t.Errorf("hep %s = %d, %q, %q", line, code, stdout, stderr)
		}
	}

	// With a credential too, nothing is sent.
	env := brainFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("an old form reached Brain") })
	brainExecute(t, env, "{}", exit.Usage, "attest", "--stdin")
	brainExecute(t, env, "", exit.Usage, "proposals", "show", id)
}
