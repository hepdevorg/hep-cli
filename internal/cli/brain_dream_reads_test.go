package cli_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const dreamSeriesID = "70000000-0000-7000-8000-0000000000d1"

const dreamCountsJSON = `"eligible":100,"waiting":40,"breakdown":{"contested":2,"changed":8,"never_checked":30},` +
	`"kinds":{"decisions":10,"learnings":30},"company_to_check":null`

// dreamQueueAnswer has one scope with entries no run can check and entries
// too long for a model; the model name carries an escape a terminal must not
// get.
var dreamQueueAnswer = `{"queue_revision":"r1","can_administer":true,"running_series_id":null,` +
	`"next_scope":"/projects/checkout","scopes":[{` + dreamCountsJSON + `,"scope":"/projects/checkout",` +
	`"scope_id":"` + dreamScopeID + `","state":"on","personal_only":true,"blocked":[{"reason":"outside_scope",` +
	`"count":3},{"reason":"too_many_dependencies","count":1}],"last_checked_at":null,` +
	`"set_aside_models":[{"model":"openai/gpt-5.5\u001b[31m","count":2}]}],"totals":{` + dreamCountsJSON + `}}`

type dreamPlanFixture struct {
	entries, calls, allowance, maxCalls, maxTokens, input, left int
	strategy, fingerprint                                       string
	pairsTooLarge, probes                                       int
	covers, mayTakeMore, setAside                               bool
}

func (p dreamPlanFixture) json() string {
	left := `[]`
	if p.setAside {
		left = `[{"scope":"/projects/checkout","scope_id":"` + dreamScopeID + `","left":15,"set_aside":[` +
			`{"item_id":"` + dreamRunID + `","reason":"answer_cut_off"},{"item_id":"` + dreamRunID2 +
			`","reason":"batch_too_large"}]}]`
	}

	return fmt.Sprintf(`{"target":null,"entries":%d,"company_to_check":null,"scopes":[{"scope":"/projects/checkout",`+
		`"scope_id":%q,"entries":%d,"company_to_check":null,"strategy":%q,"pairs":300,"pairs_too_large":%d,`+
		`"context_entries":0,"calls":%d,"input_tokens":%d}],"calls":%d,"allowance":%d,"max_calls":%d,`+
		`"max_output_tokens":%d,"input_tokens":%d,"left_queued":%d,"left_by_scope":%s,"covers_plan":%t,`+
		`"may_take_more":%t,"probe_calls":%d,"plan_fingerprint":%q}`, p.entries, dreamScopeID, p.entries,
		p.strategy, p.pairsTooLarge, p.calls, p.input, p.calls, p.allowance, p.maxCalls, p.maxTokens, p.input,
		p.left, left, p.covers, p.mayTakeMore, p.probes, p.fingerprint)
}

var dreamEstimateAnswer = func() string {
	small := dreamPlanFixture{
		entries: 25, calls: 3, allowance: 1, maxCalls: 4, maxTokens: 16384, input: 50000, left: 15,
		strategy: "all_pairs", fingerprint: "a", covers: true, setAside: true,
	}
	medium := dreamPlanFixture{
		entries: 40, calls: 6, allowance: 1, maxCalls: 7, maxTokens: 28672, input: 120000,
		strategy: "neighbours", fingerprint: "b", pairsTooLarge: 2, covers: true,
	}
	large := dreamPlanFixture{
		entries: 40, calls: 31, allowance: 1, maxCalls: 32, maxTokens: 131072, input: 400000,
		strategy: "neighbours", fingerprint: "c", covers: false, mayTakeMore: true,
	}

	return `{"queue_revision":"r1","levels":{"minimum":` + small.json() + `,"low":` + small.json() +
		`,"medium":` + medium.json() + `,"high":` + medium.json() + `,"maximum":` + large.json() + `}}`
}()

// Reading the queue spends and starts nothing, says what waits, and says
// plainly which entries no run can check and which are too long for a model.
func TestBrainDreamQueueSaysWhatWaitsAndWhatCant(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)

	out, stderr, code := d.run("", "brain", "dream-queue")
	if code != 0 {
		t.Fatalf("dream-queue = %d: %s", code, stderr)
	}

	for _, want := range []string{
		"The next run starts on /projects/checkout.",
		"/projects/checkout (on, runs on a person's own connection only)",
		"Waiting: 40 of 100 shared entries (2 contested, 8 changed, 30 never checked; 10 decisions, 30 learnings)",
		"Company entries to compare with the project: Brain doesn't track these yet",
		"Not counted as waiting: 3 entries that need an entry this scope's runs can't read",
		"Not counted as waiting: 1 entry that needs more other entries than one call holds",
		"2 entries (still waiting; another model can check them)",
		"Last checked: never",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dream-queue lacks %q:\n%s", want, out)
		}
	}

	if strings.Contains(out, "\x1b") || d.runs.Load()+d.accounts.Load()+d.gateway.Load() != 0 {
		t.Fatalf("dream-queue printed an escape or called more than Brain's read: %q", out)
	}

	out, _, code = d.run("", "brain", "dream-queue", "--json")
	if code != 0 || !strings.Contains(out, `"queue_revision":"r1"`) || !strings.Contains(out, `"set_aside_models"`) {
		t.Fatalf("dream-queue --json = %d: %s", code, out)
	}
}

// The estimate says, for every level, what a run would check and call, and
// what it leaves uncompared: pairs compared only with neighbours or never,
// entries set aside for the model, entries no run can check.
func TestBrainDreamEstimateSaysWhatIsntCompared(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)

	out, stderr, code := d.run("", "brain", "dream-estimate", "--scope", "/projects/checkout", "--model",
		"openai/gpt-5.5")
	if code != 0 {
		t.Fatalf("dream-estimate = %d: %s", code, stderr)
	}

	if body := loadString(&d.estimateBody); body != `{"scope":"/projects/checkout","model":"openai/gpt-5.5"}` {
		t.Fatalf("estimate asked %s", body)
	}

	for _, want := range []string{
		"What a run would check in /projects/checkout on openai/gpt-5.5",
		"low plans the same run as minimum.", "high plans the same run as medium.",
		"Not compared at minimum:", "15 entries stay queued for a later run.",
		"/projects/checkout: 2 of them are too long to check on openai/gpt-5.5",
		"Not compared at medium:",
		"/projects/checkout: some or all entries are compared with their nearest entries only, not with every " +
			"other (300 pairs).",
		"/projects/checkout: 2 pairs of new entries are never compared",
		"/projects/checkout: 3 entries that need an entry this scope's runs can't read: no run checks them",
		"/projects/checkout: 1 entry that needs more other entries than one call holds: no run checks them",
		"This level needs more calls than one run may make",
		"which entry is to blame",
		"Brain doesn't track yet which company entries still need comparing with the project.",
		"Reading the estimate spends nothing.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dream-estimate lacks %q:\n%s", want, out)
		}
	}

	if !strings.Contains(out, "131,072") || !strings.Contains(out, "28,672") {
		t.Errorf("dream-estimate lacks the levels' output tokens:\n%s", out)
	}

	if d.runs.Load()+d.creates.Load()+d.accounts.Load()+d.gateway.Load() != 0 {
		t.Fatal("reading an estimate started, allowed or read something it shouldn't")
	}

	// One level, and Brain's JSON as it is.
	out, _, code = d.run("", "brain", "dream-estimate", "--level", "medium")
	if code != 0 || strings.Contains(out, "minimum") || !strings.Contains(out, "Not compared at medium:") ||
		!strings.Contains(out, "--level medium") {
		t.Fatalf("--level medium = %d:\n%s", code, out)
	}

	out, _, code = d.run("", "brain", "dream-estimate", "--json")
	if code != 0 || !strings.Contains(out, `"plan_fingerprint":"c"`) {
		t.Fatalf("--json = %d: %s", code, out)
	}
}

func TestBrainDreamEstimateAnswers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, answer string
		args         []string
		code         exit.Code
		want         string
	}{
		{"nothing queued", "409 nothing_queued", nil, exit.OK, "Nothing waits to be checked in /projects/checkout."},
		{"nothing queued json", "409 nothing_queued", []string{"--json"}, exit.OK, `{"nothing_queued":true}`},
		{"entries waiting", "409 entries_waiting", []string{"--recheck"}, exit.Blocked, "Leave out --recheck."},
		{"run in progress", "409 dream_conflict", nil, exit.Conflict, "A run is in progress in /projects/checkout"},
		{"not an admin", "403 not_administrator", nil, exit.Auth, "Only workspace owners and admins"},
		{"paused", "422 policy_paused", nil, exit.Blocked, "Dreaming is paused for this scope."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newDreamFixture(t)
			setString(&d.estimate, tc.answer)

			args := append([]string{"brain", "dream-estimate", "--scope", "/projects/checkout"}, tc.args...)

			out, stderr, code := d.run("", args...)
			if code != int(tc.code) || !strings.Contains(out+stderr, tc.want) {
				t.Fatalf("%s = %d: %s%s", tc.answer, code, out, stderr)
			}
		})
	}

	d := newDreamFixture(t)

	for _, args := range [][]string{
		{"--level", "most"}, {"--scope", "/elsewhere"}, {"--model", "has space"},
	} {
		if _, _, code := d.run("", append([]string{"brain", "dream-estimate"}, args...)...); code != int(exit.Usage) {
			t.Errorf("%v = %d", args, code)
		}
	}

	d.noCalls()
}

func dreamSeriesItem(outcome, ended string, stopping bool) string {
	reason := ""
	if ended != "" {
		reason = `,"ended_reason":"` + ended + `"`
	}

	return `{"series_id":"` + dreamSeriesID + `","operation_id":"` + dreamRunID + `","level":"medium",` +
		`"recheck":false,"kind":"personal","started_at":"2026-12-21T10:00:00Z","outcome":"` + outcome + `"` +
		reason + fmt.Sprintf(`,"stopping":%t`, stopping) + `,"initiator":{"id":"` + dreamPerson + `"},` +
		`"model":"openai/gpt-5.5","cap":{"calls":7,"output_tokens":28672},"used":{"calls":3,"output_tokens":9000,` +
		`"output_tokens_incomplete":true},"left_queued":4,"scopes":[{"scope":"/projects/checkout","scope_id":"` +
		dreamScopeID + `","outcome":"partial","planned":40,"entries":20,"company_to_check":null,` +
		`"context_entries":0,"strategy":"neighbours","pairs":150,"calls":3,"output_tokens":9000,` +
		`"output_tokens_incomplete":true,"suggestion_count":1,"set_aside":[{"item_id":"` + dreamRunID2 +
		`","title":"Retry \u001b]8;;x\u0007policy","reason":"cannot_be_sent"}],"added_since":2,` +
		`"suggestions":[{"run_id":"` + dreamRunID2 + `","index":0,"action":"merge","reason":"same",` +
		`"target":{"item_id":"` + dreamRunID + `","title":"Retries","readable":true,"revision_checked":1,` +
		`"changed_since":true,"context":false},"other":{"item_id":"` + dreamRunID2 + `","title":"Backoff",` +
		`"readable":true,"revision_checked":1,"changed_since":false,"context":false}}],` +
		`"notes":[{"code":"answer_cut_off","calls":1}]}]}`
}

// A run of several calls says how it ended in words, including codes from a
// newer Brain, and, read whole, what it left out and its suggestions.
func TestBrainDreamSeries(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.series, `{"next":"`+dreamRunID2+`","series":[`+dreamSeriesItem("running", "", true)+","+
		dreamSeriesItem("ended_early", "batch_failed_before", false)+","+
		dreamSeriesItem("stopped", "a_newer_reason", false)+`]}`)

	out, stderr, code := d.run("", "brain", "dream-series", "--scope", "/projects/checkout")
	if code != 0 {
		t.Fatalf("dream-series = %d: %s", code, stderr)
	}

	for _, want := range []string{
		"running, stopping: it ends when the call in flight is published",
		"Why it ended: Brain held back a call because one like it had failed on this model; nothing was paid for it",
		"Why it ended: it ended before it was complete",
		"Used 3 of 7 calls; at least 9,000 output tokens",
		"/projects/checkout  partly done: some calls published, not the whole plan: checked 20 entries (it set " +
			"out to check 40) in 3 calls, 1 suggestion",
		// Review of hep-cli#216: a running run hasn't ended.
		"4 entries that waited when it started still wait.",
		"4 entries that waited when it started still waited when it ended.",
		// The next page keeps the scope.
		"hep brain dream-series --before " + dreamRunID2 + " --scope /projects/checkout --env qa",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dream-series lacks %q:\n%s", want, out)
		}
	}

	if loadString(&d.seriesBody) != `{"scope":"/projects/checkout"}` || strings.Contains(out, "Retry") {
		t.Fatalf("list asked %s or showed one run's detail:\n%s", loadString(&d.seriesBody), out)
	}

	setString(&d.series, `{"series":[`+dreamSeriesItem("complete", "", false)+`]}`)

	out, _, code = d.run("", "brain", "dream-series", "--operation", strings.ToUpper(dreamRunID))
	if code != 0 || loadString(&d.seriesBody) != `{"operation_id":"`+dreamRunID+`"}` {
		t.Fatalf("--operation = %d, asked %s", code, loadString(&d.seriesBody))
	}

	for _, want := range []string{
		"Compared 150 pairs of entries, some or all entries with their nearest ones only, not with every other.",
		"Not checked, still waiting: Retry ",
		"(it holds text or evidence Brain doesn't send)",
		"2 entries added while it ran wait for the next run.",
		"1 call published nothing (answer cut off); the run went on.",
		"Suggestion " + dreamRunID2 + " #0: merge Retries (changed since) with Backoff",
		"The model's reason: same",
		"Suggestions are model output, not evidence.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("one run lacks %q:\n%s", want, out)
		}
	}

	if strings.ContainsAny(out, "\x1b\x07") {
		t.Fatalf("a title reached the terminal unescaped: %q", out)
	}

	setString(&d.series, "404 not_found")

	if _, stderr, code = d.run("", "brain", "dream-series", dreamSeriesID); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "no run of several calls by that ID") {
		t.Fatalf("unknown run = %d: %s", code, stderr)
	}

	// Review of hep-cli#216: the list on a Brain without these runs.
	if _, stderr, code = d.run("", "brain", "dream-series", "--scope", "/projects/checkout"); code !=
		int(exit.NotFound) || !strings.Contains(stderr, "doesn't have runs of several calls yet, or you can't "+
		"read that scope") {
		t.Fatalf("list on an older Brain = %d: %s", code, stderr)
	}

	for _, args := range [][]string{
		{dreamSeriesID, "--scope", "/projects/checkout"},
		{"not-a-uuid"},
		{"--limit", "51"},
		{dreamSeriesID, "--operation", dreamRunID},
	} {
		if _, _, code := d.run("", append([]string{"brain", "dream-series"}, args...)...); code != int(exit.Usage) {
			t.Errorf("%v = %d", args, code)
		}
	}
}

// A run with a level shows the estimate's calls, tokens and what it doesn't
// compare before the person types start, and asks Accounts for exactly that
// cap; nothing starts without the grant.
func TestBrainDreamRunWithALevel(t *testing.T) {
	t.Parallel()

	d := newLevelFixture(t)
	setString(&d.start, "series")

	// Model 2, then the typed confirmation: the level sets the cap.
	out, stderr, code := d.launch("2\nstart\n", "--level", "medium")
	if code != 0 {
		t.Fatalf("launch = %d: %s", code, stderr)
	}

	if body := loadString(&d.estimateBody); body != `{"scope":"/projects/checkout",`+
		`"model":"anthropic/claude-sonnet-4.5"}` {
		t.Fatalf("estimate asked %s", body)
	}

	summary := stderr[strings.Index(stderr, "Review your run"):strings.Index(stderr, `Type "start"`)]
	for _, want := range []string{
		"medium, one call at a time: plans to check 40 entries; it may check more or fewer",
		"6 calls, up to 7 with the calls kept for a batch that must be split; about 120,000 input tokens",
		"Not compared", "nearest entries only", "2 pairs of new entries are never compared",
		"1 entry that needs more other entries than one call holds",
		"OpenRouter · key …a1b2 (yours)", "anthropic/claude-sonnet-4.5",
		"Up to 7 model calls and 28,672 output tokens", "Up to $0.014 for this run.",
		"Each call publishes on its own",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary)
		}
	}

	var grant struct {
		Operation                 string
		MaxCalls, MaxOutputTokens int64
	}
	if sonic.ConfigStd.UnmarshalFromString(strings.NewReplacer(`"max_calls"`, `"MaxCalls"`, `"max_output_tokens"`,
		`"MaxOutputTokens"`).Replace(loadString(&d.createBody)), &grant) != nil {
		t.Fatal("unreadable grant request")
	}

	operation := strings.TrimPrefix(grant.Operation, "brain.dream:"+dreamScopeID+":")
	if grant.MaxCalls != 7 || grant.MaxOutputTokens != 28672 {
		t.Fatalf("grant cap = %+v", grant)
	}

	want := `{"level":"medium","scopes":["` + dreamScopeID + `"],"operation_id":"` + operation + `","grant":"` +
		dreamGrantID + `","provider":"OpenRouter","connection_label":"OpenRouter · key …a1b2"}`
	if loadString(&d.runBody) != want {
		t.Fatalf("dream-run = %s", loadString(&d.runBody))
	}

	for _, want := range []string{
		"Run: " + dreamSeriesID, "hep brain dream-series " + dreamSeriesID + " --env qa",
		"hep brain dream-stop " + operation + " --scope /projects/checkout --env qa",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("success text lacks %q: %s", want, out)
		}
	}
}

func TestBrainDreamRunWithALevelNeedsTheGrant(t *testing.T) {
	t.Parallel()

	// Anything but start: nothing is allowed or started.
	d := newLevelFixture(t)
	if _, _, code := d.launch("2\nyes\n", "--level", "low"); code != 0 || d.creates.Load()+d.runs.Load() != 0 {
		t.Fatalf("declined = %d, %d grants, %d runs", code, d.creates.Load(), d.runs.Load())
	}

	// The flags only lower the cap.
	d = newLevelFixture(t)
	if _, stderr, code := d.launch("2\n", "--level", "medium", "--max-calls", "9"); code != int(exit.Usage) ||
		!strings.Contains(stderr, "can only lower the cap") || d.creates.Load() != 0 {
		t.Fatalf("raised cap = %d: %s", code, stderr)
	}

	d = newLevelFixture(t)
	setString(&d.start, "series")

	if _, stderr, code := d.launch("2\nstart\n", "--level", "medium", "--max-calls", "3"); code != 0 ||
		!strings.Contains(loadString(&d.createBody), `"max_calls":3`) ||
		!strings.Contains(stderr, "the run may stop before it has checked everything planned") {
		t.Fatalf("lowered cap = %d, grant %s: %s", code, loadString(&d.createBody), stderr)
	}

	// Review of hep-cli#216: a token cap with no room for one full answer
	// would take the permission and check nothing.
	d = newLevelFixture(t)
	if _, stderr, code := d.launch("2\n", "--level", "medium", "--max-output-tokens", "100"); code !=
		int(exit.Usage) || !strings.Contains(stderr, "at least 4,096 output tokens") || d.creates.Load() != 0 {
		t.Fatalf("tiny token cap = %d: %s", code, stderr)
	}

	// Every waiting entry too long for the model: hep says so, not that
	// everything was compared.
	d = newLevelFixture(t)
	setString(&d.estimate, strings.Replace(dreamEstimateAnswer, `"low":`+dreamPlanFixture{
		entries: 25, calls: 3, allowance: 1, maxCalls: 4, maxTokens: 16384, input: 50000, left: 15,
		strategy: "all_pairs", fingerprint: "a", covers: true, setAside: true,
	}.json(), `"low":`+dreamPlanFixture{
		left: 2, strategy: "all_pairs", fingerprint: "z", covers: true, setAside: true,
	}.json(), 1))

	if _, stderr, code := d.launch("2\n", "--level", "low"); code != int(exit.Blocked) || d.creates.Load() != 0 ||
		!strings.Contains(stderr, "2 entries are too long for that model. Choose another model") ||
		strings.Contains(stderr, "already compared") {
		t.Fatalf("all too long = %d: %s", code, stderr)
	}

	// A Brain without levels says so before anything is chosen.
	d = newDreamFixture(t)
	if _, stderr, code := d.launch("2\nstart\n", "--level", "low"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "can't run a level yet") || strings.Contains(stderr, "Models on") ||
		d.creates.Load() != 0 || d.gateway.Load() != 0 {
		t.Fatalf("older Brain = %d: %s", code, stderr)
	}

	// Nothing to check: nothing is allowed.
	d = newLevelFixture(t)
	setString(&d.estimate, "409 nothing_queued")

	if _, stderr, code := d.launch("2\n", "--level", "low"); code != 0 || d.creates.Load() != 0 ||
		!strings.Contains(stderr, "Nothing waits to be checked") {
		t.Fatalf("nothing queued = %d: %s", code, stderr)
	}

	// A Brain that refuses after the grant: the grant is withdrawn.
	d = newLevelFixture(t)
	setString(&d.start, "409 nothing_queued")

	if _, stderr, code := d.launch("2\nstart\n", "--level", "low"); d.revokes.Load() != 1 ||
		!strings.Contains(stderr, "changed after you chose") {
		t.Fatalf("refused start = %d, %d revokes: %s", code, d.revokes.Load(), stderr)
	}

	d = newLevelFixture(t)
	for _, args := range [][]string{{"--level", "most"}, {"--recheck"}, {"--level", "low", "--max-calls", "33"}} {
		if _, _, code := d.launch("", args...); code != int(exit.Usage) {
			t.Errorf("%v = %d", args, code)
		}
	}

	d.noCalls()
}

// Review of hep-cli#216: an unknown plan or queue is never shown or run as
// zero; hep stops before the summary, as for an unknown fee.
func TestBrainDreamIncompleteEstimateStopsTheRun(t *testing.T) {
	t.Parallel()

	medium := dreamPlanFixture{
		entries: 40, calls: 6, allowance: 1, maxCalls: 7, maxTokens: 28672, input: 120000,
		strategy: "neighbours", fingerprint: "b", pairsTooLarge: 2, covers: true,
	}.json()
	onlyScopes := `{"scopes":[{"scope":"/projects/checkout","scope_id":"` + dreamScopeID + `"}],"max_calls":7,` +
		`"plan_fingerprint":"b"}`

	for _, tc := range []struct{ name, estimate, queue string }{
		{"plan with only scopes", strings.ReplaceAll(dreamEstimateAnswer, medium, onlyScopes), ""},
		{"no pairs_too_large", strings.ReplaceAll(dreamEstimateAnswer, `"pairs_too_large":2,`, ""), ""},
		{"unknown strategy", strings.ReplaceAll(dreamEstimateAnswer, `"neighbours"`, `"clusters"`), ""},
		{"max_calls not calls and allowance", strings.ReplaceAll(dreamEstimateAnswer, `"max_calls":7`,
			`"max_calls":9`), ""},
		{"queue without blocked", "", strings.Replace(dreamQueueAnswer, `"blocked":[{"reason":"outside_scope",`+
			`"count":3},{"reason":"too_many_dependencies","count":1}],`, "", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			d := newLevelFixture(t)
			setString(&d.start, "series")

			if tc.estimate != "" {
				setString(&d.estimate, tc.estimate)
			}

			if tc.queue != "" {
				setString(&d.queue, tc.queue)
			}

			_, stderr, code := d.launch("2\nstart\n", "--level", "medium")
			if code != int(exit.Failure) || !strings.Contains(stderr, "incomplete") ||
				strings.Contains(stderr, "Review your run") || d.creates.Load()+d.runs.Load() != 0 {
				t.Fatalf("launch = %d, %d grants: %s", code, d.creates.Load(), stderr)
			}

			args := []string{"brain", "dream-estimate"}
			if tc.queue != "" {
				args = []string{"brain", "dream-queue"}
			}

			if out, stderr, code := d.run("", args...); code != int(exit.Failure) || out != "" ||
				!strings.Contains(stderr, "incomplete") {
				t.Fatalf("%v = %d: %s%s", args, code, out, stderr)
			}
		})
	}

	// Main's decision: a Brain from before may_take_more still answers the
	// estimate, which says what it doesn't tell; a run stays strict.
	older := strings.NewReplacer(`,"may_take_more":false`, "", `,"may_take_more":true`, "").Replace(
		dreamEstimateAnswer)
	d := newLevelFixture(t)
	setString(&d.estimate, older)

	out, stderr, code := d.run("", "brain", "dream-estimate", "--level", "medium")
	if code != 0 || !strings.Contains(out, "This hepos Brain doesn't tell whether finding an entry too long") ||
		!strings.Contains(out, "28,672") {
		t.Fatalf("estimate without may_take_more = %d: %s%s", code, out, stderr)
	}

	_, stderr, code = d.launch("2\nstart\n", "--level", "medium")
	if code != int(exit.Failure) || !strings.Contains(stderr, "incomplete") || d.creates.Load() != 0 {
		t.Fatalf("run without may_take_more = %d: %s", code, stderr)
	}

	// A queue that doesn't list the planned scope: what no run can check
	// there isn't known. The estimate says so; a run doesn't start.
	d = newLevelFixture(t)
	setString(&d.queue, strings.ReplaceAll(dreamQueueAnswer, dreamScopeID, dreamOther))

	out, _, code = d.run("", "brain", "dream-estimate", "--level", "medium")
	if code != 0 || !strings.Contains(out, "/projects/checkout: not known which entries no run can check") {
		t.Fatalf("estimate with an unlisted scope = %d:\n%s", code, out)
	}

	_, stderr, code = d.launch("2\nstart\n", "--level", "medium")
	if code != int(exit.Failure) || strings.Contains(stderr, "Review your run") || d.creates.Load() != 0 {
		t.Fatalf("run with an unlisted scope = %d: %s", code, stderr)
	}
}

// brains#100: after failed calls a plan supposes the worst, so its entries
// can be 0 while its calls only find the cause; such a run still starts. A
// plan is a careful guess, neither floor nor ceiling (a run can check more
// or fewer), and a plan of only company entries is no failure and runs.
func TestBrainDreamPlansAreACarefulGuess(t *testing.T) {
	t.Parallel()

	probing := dreamPlanFixture{
		calls: 3, allowance: 1, maxCalls: 4, maxTokens: 16384, input: 9000, left: 40,
		strategy: "all_pairs", fingerprint: "p", covers: true, mayTakeMore: true, probes: 3,
	}.json()
	estimate := `{"queue_revision":"r1","levels":{"minimum":` + probing + `,"low":` + probing + `,"medium":` +
		probing + `,"high":` + probing + `,"maximum":` + probing + `}}`

	d := newLevelFixture(t)
	setString(&d.estimate, estimate)
	setString(&d.start, "series")

	out, _, code := d.run("", "brain", "dream-estimate", "--level", "low")
	if code != 0 || !strings.Contains(out, "Entries (planned)") || !strings.Contains(out, "Left queued (about)") ||
		!strings.Contains(out, "After failed calls Brain plans carefully: 3 calls only find out which entry they "+
			"were about") || !strings.Contains(out, "About 40 entries stay queued") || strings.Contains(out, "at least") {
		t.Fatalf("estimate with probe calls = %d:\n%s", code, out)
	}

	_, stderr, code := d.launch("2\nstart\n", "--level", "low")
	if code != 0 || d.creates.Load() != 1 || d.runs.Load() != 1 ||
		!strings.Contains(stderr, "low, one call at a time: plans to check 0 entries; it may check more or fewer") ||
		strings.Contains(stderr, "nothing to check") {
		t.Fatalf("run of probe calls = %d, %d grants: %s", code, d.creates.Load(), stderr)
	}

	// Only company entries to compare, no failure: no careful-plan line, and
	// the company entries are what the calls are for.
	company := strings.ReplaceAll(strings.ReplaceAll(estimate, `"probe_calls":3`, `"probe_calls":0`),
		`"target":null,"entries":0,"company_to_check":null`, `"target":null,"entries":0,"company_to_check":12`)
	d = newLevelFixture(t)
	setString(&d.estimate, company)
	setString(&d.start, "series")

	_, stderr, code = d.launch("2\nstart\n", "--level", "low")
	if code != 0 || d.runs.Load() != 1 || strings.Contains(stderr, "plans carefully") ||
		!strings.Contains(stderr, "plans to check 0 entries and compare 12 company entries with the project") {
		t.Fatalf("company-only run = %d, %d runs: %s", code, d.runs.Load(), stderr)
	}

	// With no calls either, a plan of company entries still runs.
	d = newLevelFixture(t)
	setString(&d.estimate, strings.NewReplacer(`"calls":3,"allowance":1`, `"calls":0,"allowance":1`,
		`"max_calls":4`, `"max_calls":1`).Replace(company))
	setString(&d.start, "series")

	if _, stderr, code = d.launch("2\nstart\n", "--level", "low"); code != 0 || d.runs.Load() != 1 {
		t.Fatalf("company-only run without calls = %d: %s", code, stderr)
	}

	// After a failure whose cause is known: 0 entries, small calls, no
	// probes. It still starts, and says Brain plans carefully.
	careful := dreamPlanFixture{
		calls: 5, allowance: 1, maxCalls: 6, maxTokens: 24576, input: 9000, left: 40,
		strategy: "all_pairs", fingerprint: "c", covers: true,
	}.json()
	d = newLevelFixture(t)
	setString(&d.estimate, strings.ReplaceAll(estimate, probing, careful))
	setString(&d.start, "series")

	_, stderr, code = d.launch("2\nstart\n", "--level", "low")
	if code != 0 || d.runs.Load() != 1 || !strings.Contains(stderr, "the plan supposes the model takes no larger "+
		"batches than it has shown. The run may check more.") {
		t.Fatalf("careful run = %d, %d runs: %s", code, d.runs.Load(), stderr)
	}

	// Planned 25, checked 37: never "37 of 25".
	setString(&d.series, `{"series":[`+strings.Replace(dreamSeriesItem("complete", "", false),
		`"planned":40,"entries":20`, `"planned":25,"entries":37`, 1)+`]}`)

	out, _, code = d.run("", "brain", "dream-series")
	if code != 0 || !strings.Contains(out, "checked 37 entries (it set out to check 25)") {
		t.Fatalf("series that checked more than planned = %d:\n%s", code, out)
	}
}

// Review of hep-cli#221: the company scope has no company entries to
// compare; a project without a count is one Brain doesn't track yet.
func TestBrainDreamQueueCompanyScope(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.queue, strings.Replace(dreamQueueAnswer, `"scope":"/projects/checkout"`, `"scope":"/company"`, 1))

	out, _, code := d.run("", "brain", "dream-queue")
	if code != 0 || strings.Contains(out, "Company entries to compare") {
		t.Fatalf("company scope = %d:\n%s", code, out)
	}
}

// brains#98: company guidance a project wasn't compared with, and
// suggestions Brain left out, are said, not dropped.
func TestBrainDreamSaysWhatCompanyGuidanceWasLeftOut(t *testing.T) {
	t.Parallel()

	d := newLevelFixture(t)
	setString(&d.estimate, strings.Replace(dreamEstimateAnswer, `"levels":`,
		`"company_withheld":{"reason":"paused"},"levels":`, 1))
	setString(&d.start, "series")

	out, _, code := d.run("", "brain", "dream-estimate")
	if code != 0 || !strings.Contains(out, "Not compared with company decisions and learnings: dreaming is "+
		"paused for the company.") {
		t.Fatalf("estimate = %d:\n%s", code, out)
	}

	if _, stderr, code := d.launch("2\nstart\n", "--level", "medium"); code != 0 ||
		!strings.Contains(stderr, "Not compared        Not compared with company decisions and learnings") {
		t.Fatalf("run summary = %d: %s", code, stderr)
	}

	setString(&d.series, `{"series":[`+strings.Replace(strings.Replace(dreamSeriesItem("complete", "", false),
		`"added_since":2,`, `"added_since":2,"company_withheld":{},"not_related":{"company_entries":12,`+
			`"embedding_model":"text-embedding-3-small","distance":0.55},"suggestions_left_out":3,`+
			`"suggestions_about_guidance":1,"company_checked":30,"company_left":4,`, 1),
		`"changed_since":false,"context":false}}]`, `"changed_since":false,"context":false},"evidence":[`+
			`{"type":"entry","ref":"`+dreamRunID+`@1","title":"Retries","passage":"Run `+"`hep publish push`"+`, retry three times \u001b[31m",`+
			`"supports":"Both say retry."},{"hidden":true}]}]`, 1)+`]}`)

	out, _, code = d.run("", "brain", "dream-series", dreamSeriesID)
	for _, want := range []string{
		"Not compared with company decisions and learnings: dreaming isn't on for the company.",
		"12 company entries not compared with the project: their text-embedding-3-small embeddings are at " +
			"least 0.55 from every entry of it.",
		"Brain left out 3 suggestions: they quoted nothing their entries say.",
		"Brain left out 1 suggestion: it questioned company guidance, which a project's run only compares with, " +
			"or would change an entry no run may change (mandatory, accepted by a person, or tied to others).",
		"Compared with 30 company entries.",
		// The scope is partly done, not still running.
		"4 company entries that waited when it started still waited when it ended.",
		// What a suggestion rests on is shown where people review it.
		"Quotes Retries: \"Run `hep publish push`, retry three times ", "The model's reading: Both say retry.",
		"Quotes a passage you can't read.", "not that they support the suggestion",
	} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("series lacks %q (%d):\n%s", want, code, out)
		}
	}

	if strings.Contains(out, "\x1b") {
		t.Errorf("a quoted passage reached the terminal unescaped: %q", out)
	}
}

// brains#98 bfdc471: company text may go to the model even where the plan
// sends none; the person learns it before starting, since starting allows it.
// brains#101: a run's level and cap are only there for its starter.
func TestBrainDreamSaysCompanyTextMayGoAlong(t *testing.T) {
	t.Parallel()

	d := newLevelFixture(t)
	setString(&d.estimate, strings.ReplaceAll(dreamEstimateAnswer, `"context_entries":0,`,
		`"context_entries":0,"context_entries_at_most":5,`))
	setString(&d.start, "series")

	out, _, code := d.run("", "brain", "dream-estimate", "--level", "medium")
	if code != 0 || !strings.Contains(out, "Company text at medium: The calls may send up to 5 company entries "+
		"for /projects/checkout to the model as guidance, as the company is now") {
		t.Fatalf("estimate = %d:\n%s", code, out)
	}

	_, stderr, code := d.launch("2\nstart\n", "--level", "medium")
	summary := stderr[strings.Index(stderr, "Review your run"):strings.Index(stderr, `Type "start"`)]

	if code != 0 || !strings.Contains(summary, "Company text        The calls may send up to 5 company entries") ||
		!strings.Contains(summary, "Starting the run allows it.") {
		t.Fatalf("summary = %d:\n%s", code, summary)
	}

	// Review of hep-cli#221: none now, with dreaming off for the company, is
	// still said: each call reads the company again, and turning it on
	// meanwhile sends company text.
	d = newLevelFixture(t)
	setString(&d.estimate, strings.Replace(strings.ReplaceAll(dreamEstimateAnswer, `"context_entries":0,`,
		`"context_entries":0,"context_entries_at_most":0,`), `"levels":`, `"company_withheld":{"reason":"off"},`+
		`"levels":`, 1))
	setString(&d.start, "series")

	_, stderr, code = d.launch("2\nstart\n", "--level", "medium")
	summary = stderr[strings.Index(stderr, "Review your run"):strings.Index(stderr, `Type "start"`)]

	if code != 0 || !strings.Contains(summary, "Company text        None as the company is now; entries accepted "+
		"meanwhile, or dreaming turned on for the company, can be sent to the model as guidance.") {
		t.Fatalf("summary with none now = %d:\n%s", code, summary)
	}

	// The company itself gets no company text.
	d = newLevelFixture(t)
	setString(&d.estimate, strings.ReplaceAll(strings.ReplaceAll(dreamEstimateAnswer, `"context_entries":0,`,
		`"context_entries":0,"context_entries_at_most":0,`), `"scope":"/projects/checkout"`, `"scope":"/company"`))

	if out, _, code = d.run("", "brain", "dream-estimate", "--level", "medium"); code != 0 ||
		strings.Contains(out, "Company text") {
		t.Fatalf("company estimate = %d:\n%s", code, out)
	}

	// Not the starter: no level, no cap.
	other := strings.NewReplacer(`"level":"medium",`, "", `"cap":{"calls":7,"output_tokens":28672},`, "").Replace(
		dreamSeriesItem("running", "", false))
	setString(&d.series, `{"series":[`+other+`]}`)

	out, _, code = d.run("", "brain", "dream-series")
	if code != 0 || !strings.Contains(out, dreamSeriesID+"  running  started") ||
		!strings.Contains(out, "Used 3 calls;") || strings.Contains(out, " of 7 calls") {
		t.Fatalf("someone else's run = %d:\n%s", code, out)
	}
}

// newLevelFixture is a Brain that runs levels: dream-series answers.
func newLevelFixture(t *testing.T) *dreamFixture {
	t.Helper()

	d := newDreamFixture(t)
	setString(&d.series, `{"series":[]}`)

	return d
}

// A run of several calls is in history only once a call starts; dream-stop
// finds a queued one through dream-series and stops it.
func TestBrainDreamStopOfAQueuedSeries(t *testing.T) {
	t.Parallel()

	d := newDreamFixture(t)
	setString(&d.history, `{"runs":[]}`)
	setString(&d.series, `{"series":[`+dreamSeriesItem("queued", "", false)+`]}`)

	out, stderr, code := d.run("", "brain", "dream-stop", dreamRunID, "--scope", "/projects/checkout", "--yes")
	if code != 0 || d.stops.Load() != 1 || d.revokes.Load() != 0 || !strings.Contains(out, "Stopping.") ||
		loadString(&d.seriesBody) != `{"operation_id":"`+dreamRunID+`"}` {
		t.Fatalf("queued series = %d, %d stops: %s%s", code, d.stops.Load(), out, stderr)
	}
}
