package cli_test

import (
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// newBudgetsFixture is a Flows API whose workflow has perRun and perDay as
// its token budgets, used with a key.
func newBudgetsFixture(t *testing.T, perRun, perDay *int64) (*fixture, *fakeFlows) {
	t.Helper()

	f, fake := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	fake.budgets.Store(&map[string]*int64{"per_run": perRun, "per_day": perDay})

	return f, fake
}

// TestFlowsBudgets: set and clear change only the budgets they name, in
// text and in JSON.
func TestFlowsBudgets(t *testing.T) {
	t.Parallel()

	f, _ := newBudgetsFixture(t, new(int64(5000)), nil)

	for _, step := range []struct{ args, want string }{
		{"budgets triage-inbox", "Token budgets of triage-inbox: 5,000 per run, no limit per day (UTC).\n"},
		{
			"budgets set triage-inbox --per-day 1000000",
			"Saved. Token budgets of triage-inbox: 5,000 per run, 1,000,000 per day (UTC).\n",
		},
		{
			"budgets set triage-inbox --per-run 01000",
			"Saved. Token budgets of triage-inbox: 1,000 per run, 1,000,000 per day (UTC).\n",
		},
		{
			"budgets triage-inbox --json",
			`{"workflow":"triage-inbox","token_budgets":{"per_run":1000,"per_day":1000000}}` + "\n",
		},
		{
			"budgets clear triage-inbox --per-run --json",
			`{"workflow":"triage-inbox","token_budgets":{"per_run":null,"per_day":1000000}}` + "\n",
		},
		{
			"budgets set triage-inbox --per-run 7 --per-day 8 --json",
			`{"workflow":"triage-inbox","token_budgets":{"per_run":7,"per_day":8}}` + "\n",
		},
		{
			"budgets clear triage-inbox --per-run --per-day",
			"Saved. Token budgets of triage-inbox: no limit per run, no limit per day (UTC).\n",
		},
	} {
		if stdout := f.mustRun("", append([]string{"flows"}, strings.Fields(step.args)...)...); stdout != step.want {
			t.Fatalf("%s = %q; want %q", step.args, stdout, step.want)
		}
	}

	stdout := f.mustRun("", "flows", "get", "triage-inbox")
	if !strings.Contains(stdout, "\nToken budgets: no limit per run, no limit per day (UTC)\n") ||
		strings.Contains(stdout, "Credential") {
		t.Fatalf("get:\n%s", stdout)
	}
}

// TestFlowsBudgetsInvalid: an invalid number, or no budget named, is refused
// before any request.
func TestFlowsBudgetsInvalid(t *testing.T) {
	t.Parallel()

	f, fake := newBudgetsFixture(t, new(int64(5000)), nil)

	for _, args := range []string{
		"set triage-inbox", "set triage-inbox --per-run 0", "set triage-inbox --per-day 0",
		"set triage-inbox --per-run -5", "set triage-inbox --per-day 1.5", "set triage-inbox --per-run many",
		"set triage-inbox --per-run 0x10", "set triage-inbox --per-day 1_000",
		"set triage-inbox --per-run 10 --per-day 0", "clear triage-inbox", "clear triage-inbox --per-run=false",
	} {
		_, stderr, code := f.run("", append([]string{"flows", "budgets"}, strings.Fields(args)...)...)
		if code != int(exit.Usage) || !strings.Contains(stderr, "--per-") {
			t.Errorf("%s = %d, %q", args, code, stderr)
		}
	}

	if fake.auths.Size() != 0 {
		t.Fatal("an invalid budget reached Flows")
	}
}

// TestFlowsBudgetSpent: a spent budget exits blocked, whether Flows refuses
// the run or the watched run fails with it, and says how to change it.
func TestFlowsBudgetSpent(t *testing.T) {
	t.Parallel()

	f, fake := newBudgetsFixture(t, nil, new(int64(1000)))
	start := map[string][]string{
		"run": {"flows", "run", "triage-inbox"}, "wait": {"flows", "run", "triage-inbox", "--wait"},
		"test": {"flows", "test", "triage-inbox", "v6"},
	}

	check := func(args ...string) string {
		t.Helper()

		stdout, stderr, code := f.run("", args...)
		if code != int(exit.Blocked) ||
			!strings.Contains(stderr, "A token budget of the workflow triage-inbox is spent. "+
				"See its budgets with `hep flows budgets triage-inbox --env qa`.") ||
			strings.Contains(stderr, "no limit") || strings.Contains(stderr, "1,000") ||
			!strings.Contains(stderr, "`hep flows budgets set triage-inbox --per-run N --env qa`") ||
			!strings.Contains(stderr, "`hep flows budgets clear triage-inbox --per-run --env qa`") {
			t.Fatalf("%q = %d, %q, %q", args, code, stdout, stderr)
		}

		return stdout
	}

	fake.refuse.Store(new("budget_exceeded"))

	for _, args := range start {
		check(args...)
	}

	// Another 422 keeps the code of an invalid request.
	fake.refuse.Store(new("input_invalid"))

	for _, args := range start {
		if _, stderr, code := f.run("", args...); code != int(exit.Usage) || strings.Contains(stderr, "budget") {
			t.Fatalf("%q refused for its input = %d, %q", args, code, stderr)
		}
	}

	fake.refuse.Store(nil)
	fake.fail.Store(true)

	// A run that fails for another reason stays a failure.
	if _, stderr, code := f.run("", start["wait"]...); code != int(exit.Failure) || strings.Contains(stderr, "budget") {
		t.Fatalf("a failed run = %d, %q", code, stderr)
	}

	fake.budgetSpent.Store(true)

	for _, name := range []string{"wait", "test"} {
		if stdout := check(start[name]...); !strings.Contains(stdout, "Failed in 7.1 s: budget_exceeded: "+
			"This workflow's daily token budget is spent: 1,002 of 1,000 tokens today (UTC).\n") {
			t.Fatalf("%s:\n%s", name, stdout)
		}
	}

	stdout, stderr, code := f.run("", append(start["wait"], "--json")...)

	var refusal struct {
		Error map[string]string `json:"error"`
	}

	if code != int(exit.Blocked) || !strings.Contains(stdout, `"code":"budget_exceeded"`) ||
		sonic.UnmarshalString(stderr, &refusal) != nil || refusal.Error["code"] != "blocked" ||
		refusal.Error["problem"] != "budget_exceeded" ||
		refusal.Error["next"] != "hep flows budgets triage-inbox --env qa" {
		t.Fatalf("run --wait --json = %d, %q, %q", code, stdout, stderr)
	}
}

// TestFlowsBudgetSpentReused: a dedupe key that answers a run already failed
// on its budget is not a started run; another old failure still exits 0.
func TestFlowsBudgetSpentReused(t *testing.T) {
	t.Parallel()

	f, fake := newBudgetsFixture(t, nil, new(int64(1000)))
	args := []string{"flows", "run", "triage-inbox", "--dedupe-key", "nightly"}

	fake.reused.Store(true)

	if stdout := f.mustRun("", args...); !strings.HasPrefix(stdout, "Started run_t7k2p9 of v6") {
		t.Fatalf("a reused run that failed otherwise = %q", stdout)
	}

	fake.budgetSpent.Store(true)

	stdout, stderr, code := f.run("", args...)
	if code != int(exit.Blocked) || strings.Contains(stdout, "Started") ||
		!strings.HasPrefix(stdout, "run_t7k2p9 of v6 had already finished.\nFailed in 7.1 s: budget_exceeded: ") ||
		!strings.Contains(stderr, "A token budget of the workflow triage-inbox is spent.") {
		t.Fatalf("a reused run out of budget = %d, %q, %q", code, stdout, stderr)
	}

	stdout, stderr, code = f.run("", append(args, "--json")...)
	if code != int(exit.Blocked) || !strings.Contains(stdout, `"id":"run_t7k2p9"`) ||
		!strings.Contains(stderr, `"problem":"budget_exceeded"`) {
		t.Fatalf("a reused run out of budget, --json = %d, %q, %q", code, stdout, stderr)
	}
}

// TestFlowsBudgetsSubcommandSlug: a workflow named like a subcommand is shown
// after --, and the spent message shows it by its ID.
func TestFlowsBudgetsSubcommandSlug(t *testing.T) {
	t.Parallel()

	f, fake := newBudgetsFixture(t, new(int64(5)), nil)

	for _, slug := range []string{"set", "clear"} {
		fake.slug.Store(&slug)
		fake.refuse.Store(nil)

		if stdout := f.mustRun("", "flows", "budgets", "--env", "qa", "--", slug); stdout !=
			"Token budgets of "+slug+": 5 per run, no limit per day (UTC).\n" {
			t.Fatalf("budgets -- %s = %q", slug, stdout)
		}

		fake.refuse.Store(new("budget_exceeded"))

		if _, stderr, code := f.run("", "flows", "run", slug); code != int(exit.Blocked) ||
			!strings.Contains(stderr, "`hep flows budgets "+flowsWorkflowID+" --env qa`") {
			t.Fatalf("run %s = %d, %q", slug, code, stderr)
		}
	}
}

// TestFlowsBudgetsOlderServer: a server whose answers lack token_budgets is
// never shown as one without limits, and gets no update.
func TestFlowsBudgetsOlderServer(t *testing.T) {
	t.Parallel()

	f, fake := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	for _, args := range []string{
		"triage-inbox", "triage-inbox --json", "set triage-inbox --per-run 5", "clear triage-inbox --per-day",
	} {
		stdout, stderr, code := f.run("", append([]string{"flows", "budgets"}, strings.Fields(args)...)...)
		if code != int(exit.Blocked) || stdout != "" ||
			!strings.Contains(stderr, "this hepos Flows server does not have token budgets yet") {
			t.Fatalf("budgets %s = %d, %q, %q", args, code, stdout, stderr)
		}
	}

	fake.refuse.Store(new("budget_exceeded"))

	_, stderr, code := f.run("", "flows", "run", "triage-inbox", "--json")
	if code != int(exit.Blocked) || strings.Contains(stderr, "hep flows budgets") ||
		!strings.Contains(stderr, `"message":"The workspace's token budget is spent.","problem":"budget_exceeded"`) {
		t.Fatalf("run out of the workspace's budget = %d, %q", code, stderr)
	}

	if fake.patches.Load() != 0 {
		t.Fatal("an update reached a server without token budgets")
	}

	for _, args := range [][]string{{"get", "triage-inbox"}, {"get", "triage-inbox", "--json"}, {"ls", "--json"}} {
		if stdout := f.mustRun("", append([]string{"flows"}, args...)...); strings.Contains(stdout, "udgets") {
			t.Fatalf("%q shows token budgets:\n%s", args, stdout)
		}
	}
}

// TestFlowsLogsPaidBy: logs names who paid for each model step, a source hep
// does not know as Gateway named it, and never guesses a missing one.
func TestFlowsLogsPaidBy(t *testing.T) {
	t.Parallel()

	f, _ := newFlowsFixture(t)
	f.env = map[string]string{"HEP_FLOWS_API_KEY": flowsKey}

	var paid []string

	for line := range strings.Lines(f.mustRun("", "flows", "logs", "run_models")) {
		if _, by, ok := strings.Cut(line, "Paid by: "); ok {
			paid = append(paid, strings.TrimSpace(by))
		}
	}

	if got := strings.Join(paid, "|"); got != "a workspace provider connection|hepos credits|"+
		"a person's own subscription|partner_pool|not reported|not reported" {
		t.Fatalf("paid by %s", got)
	}

	stdout := f.mustRun("", "flows", "logs", "run_models", "--json")
	if !strings.Contains(stdout, `"credential_source":"partner_pool"`) ||
		strings.Count(stdout, `"credential_source":null`) != 2 || strings.Contains(stdout, `"credential":`) {
		t.Fatalf("logs --json:\n%s", stdout)
	}
}
