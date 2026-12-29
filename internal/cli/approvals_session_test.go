package cli_test

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Catches a change of the files that the released hep and the hepos plugins
// share with this one: their paths, their names and their exact bytes, as
// hep v0.1.50 writes them.
func TestApprovalsSessionFilesOfTheReleasedHep(t *testing.T) {
	t.Parallel()

	const (
		name     = "qa.hep.dev-" + ompSessionID + ".json"
		revision = "10c04ce872b62904793a81ec1b959b37010a8d33def14b272b8d53785e79c677"
		proposed = `"proposals":[{"at":"2026-12-26T11:59:00Z","revisions":{"` + revision +
			`":"0001-01-01T00:00:00Z"},"id":"` + proposalID + `"}]`
	)

	process := strconv.Itoa(os.Getpid())
	told := `{"told":{"` + commentID + `":{"times":1,"process":` + process + `}},` + proposed + `}`

	f := newApprovalsFixture(t)
	f.vars = inOmp()
	f.clock.Store(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC).UnixNano())
	f.said = func(int64, url.Values) (int, string) {
		return http.StatusOK, answersJSON(answerJSON(commentID, revision, "", "Hello?", 0))
	}

	sessions := filepath.Join(f.home, ".local", "state", "hep", "approvals", "sessions")
	holds := func(name, want string) {
		t.Helper()

		//nolint:gosec // G304: the fixture's own files.
		if got, err := os.ReadFile(filepath.Join(sessions, name)); err != nil || string(got) != want {
			t.Errorf("%s holds\n%s, %v, want\n%s", name, got, err, want)
		}
	}

	// The released hep told this run of the harness: it isn't told again.
	f.write(filepath.Join(sessions, name), told)

	paused := false
	f.sleep = func(context.Context, time.Duration) error {
		paused = true

		holds("process-"+process+"-qa.hep.dev", name)

		return context.Canceled
	}

	if out, errs, code := f.run("approvals", "answers", "--wait", "--while", process); code != int(exit.Interrupted) ||
		out != "" || !paused {
		t.Errorf("told again: exit %d\n%s\n%s", code, out, errs)
	}

	// Another run is told, and the record is what the released hep reads.
	f.write(filepath.Join(sessions, name), `{`+proposed+`}`)

	if out, errs, code := f.run("approvals", "answers", "--wait", "--while", process); code != int(exit.OK) {
		t.Errorf("not told: exit %d\n%s\n%s", code, out, errs)
	}

	holds(name, told)

	if out, errs, _ := f.run("approvals", "answers"); !strings.Contains(out, "Hello?") {
		t.Errorf("the answer isn't shown:\n%s\n%s", out, errs)
	}

	read := `{` + proposed + `,"read":["` + commentID + `"]}`
	holds(name, read)

	if out, _, _ := f.run("approvals", "answers"); !strings.Contains(out, "No answers this session hasn't read.") {
		t.Errorf("an answer was read twice:\n%s", out)
	}
}
