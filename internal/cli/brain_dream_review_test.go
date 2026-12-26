package cli_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// The owner: "let's have a reason when a suggestion is wrong". A verdict
// takes an optional reason of at most 500 characters, from --stdin like
// other personal text; the reason can be added or changed later without the
// verdict; a Brain that doesn't take reasons yet says so, and nothing is
// dropped quietly.
func TestBrainDreamReviewTakesAReason(t *testing.T) {
	t.Parallel()

	const policy = `{"scope":"/company","version":1,"enabled":false,"paused":true,"gates":{}}`

	reason := strings.Repeat("é", 500)
	review := `{"scope":"/company","run_id":"` + searchID + `","suggestion":2,"verdict":"inappropriate",` +
		`"reason":"` + reason + `"}`
	later := `{"scope":"/company","run_id":"` + searchID + `","suggestion":2,"reason":""}`

	var (
		published atomic.Bool
		answer    atomic.Pointer[string]
		calls     atomic.Int32
	)

	answer.Store(new(""))

	f := newFixture(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if refusal := *answer.Load(); refusal != "" {
			brainMemoryRequest(t, w, r, strings.TrimPrefix(r.URL.Path, "/v1/"))

			status, body, _ := strings.Cut(refusal, " ")

			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(map[string]int{"400": 400, "403": 403, "404": 404, "409": 409, "503": 503}[status])
			fmt.Fprint(w, body)

			return
		}

		switch r.URL.Path {
		case "/v1/dream-review":
			if got := string(brainMemoryRequest(t, w, r, "dream-review")); got != review {
				t.Errorf("verdict and reason sent as %s", got)
			}

			fmt.Fprint(w, policy)
		case "/v1/dream-review-reason":
			if got := string(brainMemoryRequest(t, w, r, "dream-review-reason")); got != later {
				t.Errorf("reason alone sent as %s", got)
			}

			published.Store(true)
			fmt.Fprint(
				w,
				`{"review":{"verdict":"inappropriate","reviewed_by":"u","reviewed_at":"2026-12-20T10:00:00Z"}}`,
			)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer server.Close()

	f.env = config.Source{"HEP_BRAIN_API_URL": server.URL}
	f.mustRun("", "--qa", "login")

	f.mustRun(review, "--qa", "brain", "dream-review", "--stdin", "--json")

	if out := f.mustRun(later, "--qa", "brain", "dream-review-reason", "--stdin", "--json"); !published.Load() ||
		!strings.Contains(out, `"verdict":"inappropriate"`) {
		t.Fatalf("changing the reason = %s", out)
	}

	// hep checks the reason, counted as Brain counts it, before sending it.
	before := calls.Load()

	for _, tc := range []struct{ operation, body string }{
		{"dream-review", strings.Replace(review, reason, reason+"é", 1)},
		{"dream-review-reason", strings.Replace(later, `"reason":""`, `"reason":"`+reason+`x"`, 1)},
		// The reason alone never carries a verdict, and needs a reason.
		{"dream-review-reason", strings.Replace(later, `"reason":""`, `"reason":"","verdict":"unsafe"`, 1)},
		{"dream-review-reason", strings.Replace(later, `,"reason":""`, ``, 1)},
	} {
		if _, stderr, code := f.run(tc.body, "--qa", "brain", tc.operation, "--stdin"); code != int(exit.Usage) {
			t.Errorf("%s %s: %d %s", tc.operation, tc.body, code, stderr)
		}
	}

	if calls.Load() != before {
		t.Error("a refused reason reached Brain")
	}

	for _, tc := range []struct {
		operation, body, refusal string
		code                     exit.Code
		want                     string
	}{
		// Today's Brain refuses a verdict with a reason as JSON it doesn't take.
		{
			"dream-review", review,
			`400 {"code":"invalid_request","detail":"The body is not the JSON this operation takes."}`,
			exit.Usage, "this Brain doesn't take a reason for a verdict yet, and nothing was saved, not even the " +
				"verdict; give the verdict without reason",
		},
		// and has no route for a reason on its own.
		{
			"dream-review-reason", later, `404 {"code":"not_found"}`, exit.NotFound,
			"this Brain can't take a reason for a verdict yet, and nothing was saved",
		},
		{
			"dream-review-reason", later, `403 {"code":"not_your_review"}`, exit.Auth,
			"only the owner who gave the verdict can change its reason",
		},
		{
			"dream-review-reason", later, `409 {"code":"dream_not_reviewed"}`, exit.Conflict,
			"nobody has given a verdict on that suggestion",
		},
		// A second verdict, sent to add a reason, points at the reason alone.
		{
			"dream-review", review, `409 {"code":"dream_conflict"}`, exit.Conflict,
			"if the suggestion already has your verdict, add the reason with `hep brain dream-review-reason --stdin",
		},
		{
			"dream-review-reason", later, `503 {"code":"pilot_stopped"}`, exit.Blocked,
			"hepos Brain is stopped, and nothing was saved",
		},
		// A verdict without a reason refused as before.
		{
			"dream-review", strings.Replace(review, `,"reason":"`+reason+`"`, ``, 1),
			`409 {"code":"dream_conflict"}`, exit.Conflict, "Brain dream state changed",
		},
	} {
		answer.Store(&tc.refusal)

		_, stderr, code := f.run(tc.body, "--qa", "brain", tc.operation, "--stdin")
		if code != int(tc.code) || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s answered %s: %d %s", tc.operation, tc.refusal, code, stderr)
		}
	}
}

// Reading a run's suggestions shows an owner's verdict and their reason,
// made safe for the terminal, also on a finding an earlier run raised.
func TestBrainDreamSeriesShowsTheVerdictAndWhy(t *testing.T) {
	t.Parallel()

	review := `"review":{"verdict":"inappropriate","reason":"Both rules stand\u001b[31m","reviewed_by":"u",` +
		`"reviewed_at":"2026-12-20T10:00:00Z"},`
	item := strings.Replace(dreamSeriesItem("complete", "", false), `"action":"merge","reason":"same",`,
		review+`"action":"merge","reason":"same",`, 1)
	item = strings.Replace(item, `"notes":[`, `"already_raised":[{"run_id":"`+dreamRunID2+`","index":0,`+
		`"review":{"verdict":"unsafe","reviewed_by":"u","reviewed_at":"2026-12-19T10:00:00Z"},`+
		`"action":"finding","reason":"older","target":{"item_id":"`+dreamRunID+`","title":"Retries",`+
		`"readable":true,"revision_checked":1,"changed_since":false,"context":false}}],"notes":[`, 1)

	d := newLevelFixture(t)
	setString(&d.series, `{"series":[`+item+`]}`)

	// Dates are local, as when the run started.
	day := func(at string) string {
		t.Helper()

		when, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}

		return when.Local().Format(time.DateOnly)
	}

	out, _, code := d.run("", "brain", "dream-series", dreamSeriesID)
	for _, want := range []string{
		"\n      An owner judged inappropriate on " + day("2026-12-20T10:00:00Z") + ", saying: Both rules stand\\x1b[31m\n",
		"An earlier run raised it as " + dreamRunID2 + " #0, and an owner judged unsafe on " +
			day("2026-12-19T10:00:00Z") + "\n",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("series lacks %q (%d):\n%s", want, code, out)
		}
	}

	if strings.Contains(out, "\x1b") {
		t.Errorf("unescaped reason:\n%q", out)
	}
}
