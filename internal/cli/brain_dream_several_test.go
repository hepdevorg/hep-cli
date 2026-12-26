package cli_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	dreamBillingID = "70000000-0000-4000-8000-0000000000f2"
	dreamLiveID    = "70000000-0000-4000-8000-0000000000f3"
)

// dreamSeveralScopes is the estimate of a workspace with two scopes to check
// and one passed over, as brains#101 answers it.
func dreamSeveralScopes(passedOver bool) string {
	billing := `{"scope":"/projects/billing","scope_id":"` + dreamBillingID + `","entries":10,` +
		`"company_to_check":null,"strategy":"all_pairs","pairs":45,"pairs_too_large":0,"context_entries":0,` +
		`"calls":2,"input_tokens":1000}`
	estimate := strings.ReplaceAll(dreamEstimateAnswer, `}],"calls":`, `},`+billing+`],"calls":`)

	if passedOver {
		estimate = strings.Replace(estimate, `"levels":`, `"passed_over":[{"scope":"/projects/live","scope_id":"`+
			dreamLiveID+`","reason":"in_progress"}],"levels":`, 1)
	}

	return estimate
}

var dreamSeveralQueue = strings.Replace(dreamQueueAnswer, `}],"totals"`, `},{`+dreamCountsJSON+
	`,"scope":"/projects/billing","scope_id":"`+dreamBillingID+`","state":"on","personal_only":false,"blocked":[],`+
	`"last_checked_at":null,"set_aside_models":[],"running_series_id":"`+dreamSeriesID+`"}],"totals"`, 1)

// brains#101: --level without --scope runs over every scope the estimate
// plans, on one grant whose operation names the workspace, and the summary
// says which scopes and which were left out.
func TestBrainDreamRunOverSeveralScopes(t *testing.T) {
	t.Parallel()

	d := newLevelFixture(t)
	setString(&d.estimate, dreamSeveralScopes(true))
	setString(&d.queue, dreamSeveralQueue)
	setString(&d.start, "series")

	out, stderr, code := d.run("2\nstart\n", "brain", "dream-run", "--level", "medium")
	if code != 0 {
		t.Fatalf("run = %d: %s", code, stderr)
	}

	if body := loadString(&d.estimateBody); body != `{"model":"anthropic/claude-sonnet-4.5"}` {
		t.Fatalf("estimate asked %s", body)
	}

	summary := stderr[strings.Index(stderr, "Review your run"):strings.Index(stderr, `Type "start"`)]
	for _, want := range []string{
		"Scopes              Taking turns, one call at a time, on one cap; each gets its planned calls before " +
			"any gets more.",
		"  /projects/billing: 10 entries, 2 calls",
		"Left out            /projects/live: a run is in progress there.",
		"Changed guidance in these scopes, and the approved documentation each one's settings name:",
		"  /projects/billing: up to ",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}

	if !strings.Contains(loadString(&d.createBody), `"operation":"brain.dream:workspace:`) ||
		!strings.Contains(loadString(&d.runBody), `"scopes":["`+dreamScopeID+`","`+dreamBillingID+`"]`) ||
		strings.Contains(loadString(&d.runBody), `"scope":`) {
		t.Fatalf("grant %s, run %s", loadString(&d.createBody), loadString(&d.runBody))
	}

	if !strings.Contains(out, "hep brain dream-stop ") || strings.Contains(out, "--scope") {
		t.Fatalf("follow-up names a scope: %s", out)
	}

	// A Brain before runs over several scopes: refused before the summary.
	d = newLevelFixture(t)
	setString(&d.estimate, dreamSeveralScopes(false))
	setString(&d.queue, dreamSeveralQueue)

	_, stderr, code = d.run("2\nstart\n", "brain", "dream-run", "--level", "medium")
	if code != int(exit.Blocked) || !strings.Contains(stderr, "runs one scope at a time. Add --scope") ||
		strings.Contains(stderr, "Review your run") || d.creates.Load() != 0 {
		t.Fatalf("older Brain = %d: %s", code, stderr)
	}

	// One scope planned without --scope: the grant names that scope.
	d = newLevelFixture(t)
	setString(&d.start, "series")

	if _, stderr, code = d.run("2\nstart\n", "brain", "dream-run", "--level", "medium"); code != 0 ||
		!strings.Contains(loadString(&d.createBody), `"operation":"brain.dream:`+dreamScopeID+`:`) {
		t.Fatalf("one scope = %d, grant %s: %s", code, loadString(&d.createBody), stderr)
	}

	// A scope that changed between the estimate and the start: hep can't
	// name it, withdraws the permission and says a new estimate leaves it
	// out.
	for problem, want := range map[string]string{
		"409 dream_conflict": "A run started meanwhile in a scope this run covers",
		"422 policy_paused":  "Dreaming was turned off or paused in a scope this run covers",
		"404 not_found":      "You can no longer read a scope this run covers",
	} {
		d = newLevelFixture(t)
		setString(&d.estimate, dreamSeveralScopes(true))
		setString(&d.queue, dreamSeveralQueue)
		setString(&d.start, problem)

		_, stderr, code = d.run("2\nstart\n", "brain", "dream-run", "--level", "medium")
		if code == 0 || !strings.Contains(stderr, want) || !strings.Contains(stderr, "a new estimate leaves "+
			"that scope out") || d.revokes.Load() != 1 {
			t.Fatalf("%s = %d, %d revokes: %s", problem, code, d.revokes.Load(), stderr)
		}
	}

	// A scope with no calls planned is reached only if calls are left.
	d = newLevelFixture(t)
	setString(&d.estimate, strings.ReplaceAll(dreamSeveralScopes(true), `"entries":10,`, `"entries":0,`))
	setString(&d.estimate, strings.ReplaceAll(loadString(&d.estimate), `"calls":2,"input_tokens":1000}`,
		`"calls":0,"input_tokens":0}`))
	setString(&d.queue, dreamSeveralQueue)

	_, stderr, _ = d.run("2\nn\n", "brain", "dream-run", "--level", "medium")
	if !strings.Contains(stderr, "If calls are left   /projects/billing") ||
		strings.Contains(stderr, "/projects/billing: 0 entries") {
		t.Fatalf("scope without calls:\n%s", stderr)
	}

	// A project with only company entries to compare is planned, with calls
	// or already compared.
	company := strings.ReplaceAll(dreamSeveralScopes(true), `"entries":10,"company_to_check":null`,
		`"entries":0,"company_to_check":12`)

	for calls, want := range map[string]string{
		`"calls":2,`: "/projects/billing: 0 entries and 12 company entries, 2 calls",
		`"calls":0,`: "/projects/billing: 0 entries and 12 company entries already compared by earlier calls; no call",
	} {
		d = newLevelFixture(t)
		setString(&d.estimate, strings.ReplaceAll(company, `"calls":2,"input_tokens":1000}`,
			calls+`"input_tokens":1000}`))
		setString(&d.queue, dreamSeveralQueue)

		_, stderr, _ = d.run("2\nn\n", "brain", "dream-run", "--level", "medium")
		if !strings.Contains(stderr, want) || strings.Contains(stderr, "If calls are left") {
			t.Fatalf("company only, %s:\n%s", calls, stderr)
		}
	}

	// No --scope and no --level is still refused before anything is read.
	d = newLevelFixture(t)
	if _, _, code = d.run("", "brain", "dream-run", "--model", "x"); code != int(exit.Usage) {
		t.Fatalf("no scope, no level = %d", code)
	}

	d.noCalls()
}

// A run over several scopes is stopped by the operation ID dream-run printed,
// without --scope: dream-series finds it for its starter.
func TestBrainDreamStopARunOverSeveralScopes(t *testing.T) {
	t.Parallel()

	item := strings.Replace(dreamSeriesItem("running", "", false), `"kind":"personal"`,
		`"kind":"personal","grant_id":"`+dreamGrantID+`","provider":"OpenRouter"`, 1)

	d := newLevelFixture(t)
	setString(&d.series, `{"series":[`+item+`]}`)

	out, stderr, code := d.run("y\n", "brain", "dream-stop", dreamRunID)
	if code != 0 || d.stops.Load() != 1 || loadString(&d.stopBody) != `{"operation_id":"`+dreamRunID+`"}` ||
		loadString(&d.seriesBody) != `{"operation_id":"`+dreamRunID+`"}` ||
		!strings.Contains(stderr, "Stop this run? all its scopes") || !strings.Contains(out, "Stopping.") {
		t.Fatalf("stop = %d, %d stops: %s%s", code, d.stops.Load(), out, stderr)
	}

	out, stderr, code = d.run("y\n", "brain", "dream-stop", dreamRunID, "--withdraw")
	if code != 0 || d.revokes.Load() != 1 || loadString(&d.revoked) != dreamGrantID {
		t.Fatalf("withdraw = %d, %d revokes: %s%s", code, d.revokes.Load(), out, stderr)
	}

	// dream-series doesn't list a run to a starter who can't read its
	// scopes now: their grant finds it, and Brain stops it.
	setString(&d.series, "404 not_found")
	setString(&d.grantOperation, "brain.dream:workspace:"+dreamRunID)

	stops := d.stops.Load()
	if out, stderr, code = d.run("y\n", "brain", "dream-stop", dreamRunID); code != 0 ||
		d.stops.Load() != stops+1 || loadString(&d.listOperation) != "" || !strings.Contains(out, "Stopping.") {
		t.Fatalf("access lost = %d: %s%s", code, out, stderr)
	}

	// A lost start of one planned scope: Brain doesn't know the run, so hep
	// offers to withdraw the permission, and does.
	setString(&d.grantOperation, "brain.dream:"+dreamScopeID+":"+dreamRunID)
	setString(&d.stop, "404 not_found")

	revokes := d.revokes.Load()
	if out, stderr, code = d.run("y\ny\n", "brain", "dream-stop", dreamRunID); code != 0 ||
		d.revokes.Load() != revokes+1 || !strings.Contains(stderr, "Brain doesn't know this run") {
		t.Fatalf("lost start = %d, %d revokes: %s%s", code, d.revokes.Load(), out, stderr)
	}

	// Neither Brain nor Accounts knows it.
	setString(&d.grantOperation, "brain.dream:workspace:"+dreamBillingID)

	if _, stderr, code = d.run("y\n", "brain", "dream-stop", dreamRunID); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "none of your latest permissions") {
		t.Fatalf("unknown = %d: %s", code, stderr)
	}
}

// brains#101 and #104: each scope says why it ended, in words; the estimate
// names scopes passed over, small calls before the start, and scopes no run
// on the model takes.
func TestBrainDreamSaysWhatEachScopeDid(t *testing.T) {
	t.Parallel()

	d := newLevelFixture(t)
	two := strings.Replace(dreamSeriesItem("complete", "", false), `"outcome":"partial",`,
		`"outcome":"partial","ended_reason":"access_lost",`, 1)
	small := strings.Replace(dreamSeriesItem("complete", "", false), `"outcome":"partial",`,
		`"outcome":"partial","ended_reason":"model_too_small","entries_at_once":3,`, 1)
	setString(&d.series, `{"series":[`+two+`,`+small+`]}`)

	out, _, code := d.run("", "brain", "dream-series")
	if code != 0 || !strings.Contains(out, "partly done: some calls published, not the whole plan: its starter can "+
		"no longer read the scope") || !strings.Contains(out, "the model answered at most 3 entries at once, so this "+
		"scope would take more than three full runs") {
		t.Fatalf("series = %d:\n%s", code, out)
	}

	limited := strings.ReplaceAll(dreamSeveralScopes(true), `"calls":2,"input_tokens":1000}`,
		`"calls":2,"input_tokens":1000,"model_limit":{"entries_at_once":4,"calls_at_least":40}}`)
	limited = strings.Replace(limited, `"left_by_scope":[]`, `"left_by_scope":[{"scope":"/projects/billing",`+
		`"scope_id":"`+dreamBillingID+`","left":0,"model_too_small":{"entries_at_once":1,"calls_at_least":null}}]`, 1)
	setString(&d.estimate, limited)
	setString(&d.queue, dreamSeveralQueue)

	out, _, code = d.run("", "brain", "dream-estimate", "--model", "tiny/model")
	for _, want := range []string{
		"Left out of every level: /projects/live: a run is in progress there.",
		"Small calls at medium: /projects/billing: many small calls: tiny/model answered at most 4 entries at " +
			"once; finishing it takes at least 40 calls, over as many runs as that needs. The run makes at most " +
			"7 calls; starting it allows them.",
		"/projects/billing: no run on this model takes it: tiny/model answered at most 1 entry at once; it can't " +
			"take two entries at once. Another model may.",
		"`hep brain dream-run --level LEVEL --env qa`",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("estimate lacks %q (%d):\n%s", want, code, out)
		}
	}

	// The queue says where a run is in progress.
	out, _, code = d.run("", "brain", "dream-queue")
	if code != 0 ||
		!strings.Contains(out, "A run is in progress here: `hep brain dream-series "+dreamSeriesID+" --env qa`") {
		t.Fatalf("queue = %d:\n%s", code, out)
	}

	// Brain refuses a start when every scope is too large for the model.
	d = newLevelFixture(t)
	setString(&d.start, "409 model_too_small")

	if _, stderr, code := d.launch("2\nstart\n", "--level", "medium"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "too large for this model") || d.revokes.Load() != 1 {
		t.Fatalf("model too small = %d, %d revokes: %s", code, d.revokes.Load(), stderr)
	}
}

// brains#101: the usual coverage level is read by anyone and changed by
// owners and admins against the version they read; it starts nothing.
func TestBrainDreamDefaults(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.defaults, `{"level":"medium","version":0,"can_change":true,"last_models":[{"connection_id":"`+
		dreamOpenKey+`","model":"openai/gpt-5.5\u001b[31m","used_at":"2026-12-21T10:00:00Z"}]}`)

	out, _, code := d.run("", "brain", "dream-defaults")
	if code != 0 || !strings.Contains(out, "Usual coverage level: medium (nobody has chosen one yet).") ||
		!strings.Contains(out, "it starts nothing") || !strings.Contains(out, dreamOpenKey+"  openai/gpt-5.5") ||
		strings.Contains(out, "\x1b") {
		t.Fatalf("read = %d:\n%s", code, out)
	}

	out, _, code = d.run("", "brain", "dream-defaults", "--level", "high")
	if code != 0 || loadString(&d.defaultsBody) != `{"level":"high","expected_version":0}` ||
		!strings.Contains(out, "Usual coverage level: medium, was medium.") {
		t.Fatalf("change = %d, sent %s:\n%s", code, loadString(&d.defaultsBody), out)
	}

	setString(&d.defaults, `{"level":"low","version":2,"can_change":false,"last_models":[]}`)

	if _, stderr, code := d.run("", "brain", "dream-defaults", "--level", "high"); code != int(exit.Auth) ||
		!strings.Contains(stderr, "Only workspace owners and admins") ||
		loadString(&d.defaultsBody) != `{}` {
		t.Fatalf("member = %d: %s", code, stderr)
	}

	setString(&d.defaults, "503 pilot_stopped")

	if _, stderr, code := d.run("", "brain", "dream-defaults"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "hepos Brain is stopped") {
		t.Fatalf("stopped Brain = %d: %s", code, stderr)
	}

	setString(&d.defaults, "404 not_found")

	if _, stderr, code := d.run("", "brain", "dream-defaults"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "no usual coverage level yet") {
		t.Fatalf("older Brain = %d: %s", code, stderr)
	}

	if _, _, code := d.run("", "brain", "dream-defaults", "--level", "most"); code != int(exit.Usage) {
		t.Fatalf("bad level = %d", code)
	}
}

// brains 0ef8b07: the model's own output limit, as Gateway lists it, goes
// with the estimate and the run, so the estimate counts what failed on a
// model with a low limit; a Brain whose estimate doesn't take it is asked
// again without it.
func TestBrainDreamSendsTheModelOutputLimit(t *testing.T) {
	t.Parallel()

	models := func(limit string) string {
		return strings.Replace(dreamModels, `"display_name":"Claude Sonnet 4.5","run_grant_available":true`,
			`"display_name":"Claude Sonnet 4.5","run_grant_available":true,"max_output_tokens":`+limit, 1)
	}

	for limit, want := range map[string]string{
		"4096": `"model_max_output_tokens":4096`, "2000000": `"model_max_output_tokens":1000000`, "100": "", "null": "",
	} {
		d := newLevelFixture(t)
		setString(&d.models, models(limit))
		setString(&d.start, "series")

		if _, stderr, code := d.launch("2\nstart\n", "--level", "medium"); code != 0 {
			t.Fatalf("limit %s = %d: %s", limit, code, stderr)
		}

		for name, body := range map[string]string{
			"estimate": loadString(&d.estimateBody), "run": loadString(&d.runBody),
		} {
			if want == "" && strings.Contains(body, "model_max_output_tokens") ||
				want != "" && !strings.Contains(body, want) {
				t.Errorf("limit %s: %s sent %s", limit, name, body)
			}
		}
	}

	d := newLevelFixture(t)
	setString(&d.models, models("4096"))
	setString(&d.start, "series")
	d.estimateWithoutLimit.Store(true)

	if _, stderr, code := d.launch("2\nstart\n", "--level", "medium"); code != 0 || d.estimates.Load() != 2 ||
		strings.Contains(loadString(&d.estimateBody), "model_max_output_tokens") ||
		!strings.Contains(loadString(&d.runBody), `"model_max_output_tokens":4096`) {
		t.Fatalf("older estimate = %d, %d estimates, run %s: %s", code, d.estimates.Load(),
			loadString(&d.runBody), stderr)
	}
}

// brains#130: one suggestion carries the other ways the model put the same
// finding. A run read whole names this run's findings an earlier run raised:
// they aren't suggestions again, so it doesn't look as if it found nothing,
// and calls that found one again count once.
func TestBrainDreamSeriesSaysWhatWasFoundAgain(t *testing.T) {
	t.Parallel()

	found := func(runID string, index int, series, reason string) string {
		withSeries := ""
		if series != "" {
			withSeries = `"series_id":"` + series + `",`
		}

		return `{"run_id":"` + runID + `","index":` + strconv.Itoa(index) + `,` + withSeries +
			`"action":"finding","reason":"` + reason + `","target":{"item_id":"` + dreamRunID + `","title":"Retries",` +
			`"readable":true,"revision_checked":1,"changed_since":false,"context":false},"other":{"item_id":"` +
			dreamRunID2 + `","title":"Backoff","readable":true,"revision_checked":1,"changed_since":false,` +
			`"context":false},"evidence":[{"title":"Retries","passage":"three tries","supports":"x"}]}`
	}

	item := dreamSeriesItem("complete", "", false)
	item = strings.Replace(item, `"action":"merge","reason":"same",`,
		`"action":"merge","reason":"same","also":["one says three tries\u001b[31m","the other says five"],`, 1)
	item = strings.Replace(item, `"notes":[`, `"already_raised":[`+
		found(
			dreamRunID,
			2,
			dreamSeriesID,
			"three or five",
		)+","+found(dreamRunID, 2, dreamSeriesID, "again, three")+","+
		found(dreamRunID2, 0, "", "older")+`],"notes":[`, 1)

	d := newLevelFixture(t)
	setString(&d.series, `{"series":[`+item+`]}`)

	out, _, code := d.run("", "brain", "dream-series", dreamSeriesID)
	for _, want := range []string{
		"1 suggestion and 2 findings raised before",
		"      The model's reason: same\n      Also put as: one says three tries\\x1b[31m\n" +
			"      Also put as: the other says five\n",
		"    Found again: finding on Retries with Backoff. An earlier run raised it as " + dreamRunID + " #2 (run " +
			dreamSeriesID + "); if nobody has reviewed it yet, review it there.\n" +
			"      The model's reason: three or five\n",
		"      The model's reason: again, three\n",
		// A finding of a run without a series names no series.
		"An earlier run raised it as " + dreamRunID2 + " #0; if nobody",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("series lacks %q (%d):\n%s", want, code, out)
		}
	}

	// Repeats quoting the same words show them once, with one note on what Brain checked.
	if strings.Count(out, "Found again:") != 2 || strings.Count(out, "Quotes Retries: \"three tries\"") != 2 ||
		strings.Count(out, "Brain checked that the quoted words") != 2 || strings.Contains(out, "\x1b") {
		t.Errorf("found again twice, quotes once per block, escaped:\n%q", out)
	}
}
