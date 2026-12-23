package cli_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/style"
)

// usageTotals are the Gateway's nine members, with the two estimates given.
func usageTotals(own, workspace string) string {
	return `"requests":1450,"input_tokens":{"count":91000000,"unknown":3},` +
		`"cached_input_tokens":{"count":80000000,"unknown":7},"output_tokens":{"count":1240000,"unknown":3},` +
		`"charged":{"micros":0,"unknown":0},"own_connection_cost":{"micros":4100000,"unknown":900},` +
		`"own_connection_estimate":` + own + `,"workspace_key_cost":{"micros":700000,"unknown":0},` +
		`"workspace_key_estimate":` + workspace
}

// allTokens and noTokens are totals with every token count known, and none.
func allTokens(totals string) string {
	return strings.NewReplacer(`"unknown":3`, `"unknown":0`, `"unknown":7`, `"unknown":0`).Replace(totals)
}

func noTokens(totals string) string {
	return strings.NewReplacer(`91000000,"unknown":3`, `0,"unknown":1450`, `80000000,"unknown":7`, `0,"unknown":1450`,
		`1240000,"unknown":3`, `0,"unknown":1450`).Replace(totals)
}

func amount(micros, unknown int64) string {
	return fmt.Sprintf(`{"micros":%d,"unknown":%d}`, micros, unknown)
}

const (
	usageNone    = `{"micros":0,"unknown":0}`
	usageMonth   = `"2026-12-01T00:00:00Z"`
	usageModels  = `[{"model":"claude-opus-5.5","paid_by":"own_connection",%[1]s},{"model":"claude-opus-5.5","paid_by":"hepos",%[1]s}]`
	usageCharged = `{"period":"month","spent":{"micros":120000,"unknown":0},"today":{"micros":0,"unknown":0},"budgets":[]`
)

func usageBody(since, today, month, models, others string) string {
	return `{"since":` + since + `,"month":{` + month + `},"today":{` + today + `},"models":` + models + others + `}`
}

func newUsageFixture(t *testing.T) *overviewFixture {
	t.Helper()

	f := newOverviewFixture(t)
	f.now = func() time.Time { return time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC) }
	f.issuer.offset.Store(int64(time.Until(f.now())))
	f.login("--replace")

	return f
}

// TestOverviewPassesUsageOn: the Gateway's usage is passed on as it is. Its amounts
// stay apart, and what hepos charged is what it was without it.
func TestOverviewPassesUsageOn(t *testing.T) {
	t.Parallel()

	f := newUsageFixture(t)
	totals := usageTotals(amount(48200000, 2), amount(700000, 0))
	usage := usageBody(usageMonth, totals, totals, fmt.Sprintf(usageModels, totals),
		`,"other_models":{"count":3,`+totals+`}`)
	f.answers[spendingRead] = usageCharged + `,"usage":` + usage + `}`

	spending := f.overview()["spending"]
	if spending["today_usd"] != "0.00" || spending["month_usd"] != "0.12" {
		t.Errorf("usage changed what hepos charged: %v", spending)
	}

	var want any
	if err := sonic.UnmarshalString(usage, &want); err != nil {
		t.Fatal(err)
	}

	got, err := sonic.ConfigStd.MarshalToString(spending["usage"])
	if err != nil {
		t.Fatal(err)
	}

	if expected, err := sonic.ConfigStd.MarshalToString(want); err != nil || got != expected {
		t.Errorf("usage = %s\nwant %s (%v)", got, expected, err)
	}
}

func TestOverviewUsageText(t *testing.T) {
	t.Parallel()

	const (
		link = "           https://app.llm.qa.hep.dev/?section=analytics&view=plans&workspace=" + acmeWorkspace + "\n"
		used = "           1,450 requests · 92.2M+ tokens\n           top claude-opus-5.5\n"
	)

	f := newUsageFixture(t)

	for name, tc := range map[string]struct{ since, today, month, want string }{
		"own and workspace keys": {
			since: usageMonth,
			today: usageTotals(amount(4050000, 0), amount(700000, 0)),
			month: usageTotals(amount(48200000, 0), amount(700000, 0)),
			want: "Spending   today: hepos $0.00 · BYOK ~$4.75\n" +
				"           month: hepos $0.12 · BYOK ~$48.90\n" + used +
				"           ~ estimate at list price · + at least this much\n",
		},
		"some known": {
			since: usageMonth,
			today: usageTotals(amount(0, 5), usageNone),
			month: usageTotals(amount(48200000, 1), amount(0, 2)),
			want: "Spending   today: hepos $0.00\n" +
				"           BYOK cost not known for 5 requests\n" +
				"           month: hepos $0.12 · BYOK ~$48.20+\n" + used +
				"           ~ estimate at list price · + at least this much\n",
		},
		"none known": {
			since: usageMonth,
			today: usageTotals(usageNone, usageNone),
			month: noTokens(usageTotals(amount(0, 1449), amount(0, 1))),
			want: "Spending   today: hepos $0.00\n" +
				"           month: hepos $0.12 · BYOK cost not known\n" +
				"           1,450 requests · tokens not known\n" +
				"           top claude-opus-5.5\n",
		},
		"under a cent and more": {
			since: usageMonth,
			today: usageTotals(usageNone, usageNone),
			month: usageTotals(amount(3000, 4), usageNone),
			want: "Spending   today: hepos $0.00\n" +
				"           month: hepos $0.12 · BYOK ~$0.003+\n" + used +
				"           ~ estimate at list price · + at least this much\n",
		},
		"no keys used": {
			since: usageMonth,
			today: usageTotals(usageNone, usageNone),
			month: allTokens(usageTotals(usageNone, usageNone)),
			want: "Spending   today: hepos $0.00\n" +
				"           month: hepos $0.12\n" +
				"           1,450 requests · 92.2M tokens\n           top claude-opus-5.5\n",
		},
		"records that start later": {
			since: `"2026-12-10T08:00:00Z"`,
			today: usageTotals(usageNone, usageNone),
			month: allTokens(usageTotals(amount(3000, 0), usageNone)),
			want: "Spending   today: hepos $0.00\n" +
				"           month: hepos $0.12 · BYOK ~<$0.01 · since Dec 10\n" +
				"           1,450 requests · 92.2M tokens\n           top claude-opus-5.5\n" +
				"           ~ estimate at list price\n",
		},
		"records that start later, no keys used": {
			since: `"2026-12-20T08:00:00Z"`,
			today: usageTotals(usageNone, usageNone),
			month: allTokens(usageTotals(usageNone, usageNone)),
			want: "Spending   today: hepos $0.00\n" +
				"           month: hepos $0.12\n" +
				"           1,450 requests · since Dec 20 · 92.2M tokens\n" +
				"           top claude-opus-5.5\n",
		},
	} {
		f.answers[spendingRead] = usageCharged + `,"usage":` +
			usageBody(tc.since, tc.today, tc.month, fmt.Sprintf(usageModels, tc.month), "") + `}`

		out := f.mustRun("", "overview")
		if _, spending, _ := strings.Cut(out, "\n"); !strings.HasPrefix(spending, tc.want+link) {
			t.Errorf("%s:\n%s\nwant\n%s", name, out, tc.want+link)
		}
	}

	// The same rules for what hepos charged, also without a usage to compare.
	for charged, want := range map[string]string{
		amount(3000, 4): "month: hepos $0.003+\n", amount(3000, 0): "month: hepos <$0.01\n",
		amount(0, 1): "month: hepos cost not known for 1 request\n",
	} {
		f.answers[spendingRead] = `{"period":"month","spent":` + charged + `,"budgets":[]}`

		out := f.mustRun("", "overview")
		if legend := strings.Contains(out, "+ at least this much"); !strings.Contains(out, want) ||
			legend != strings.Contains(want, "+") {
			t.Errorf("charged %s:\n%s\nwant %s", charged, out, want)
		}
	}

	// Nobody used anything: hepos's zero is real and there is nothing to add.
	f.answers[spendingRead] = usageCharged + `,"usage":` + usageBody(usageMonth, emptyUsage, emptyUsage, "[]", "") + `}`

	if out := f.mustRun("", "overview"); !strings.Contains(out, "month: hepos $0.12\n"+link) {
		t.Errorf("an unused month:\n%s", out)
	}
}

const emptyUsage = `"requests":0,"input_tokens":{"count":0,"unknown":0},"cached_input_tokens":{"count":0,"unknown":0},` +
	`"output_tokens":{"count":0,"unknown":0},"charged":` + usageNone + `,"own_connection_cost":` + usageNone +
	`,"own_connection_estimate":` + usageNone + `,"workspace_key_cost":` + usageNone + `,"workspace_key_estimate":` +
	usageNone

// TestOverviewUsageUnreadable: a usage hep cannot trust is left out, and the
// rest of the spending stays.
func TestOverviewUsageUnreadable(t *testing.T) {
	t.Parallel()

	f := newUsageFixture(t)
	good := usageTotals(amount(48200000, 0), usageNone)
	models := fmt.Sprintf(usageModels, good)

	for name, usage := range map[string]string{
		"null":             `null`,
		"another type":     `"later"`,
		"no since":         usageBody(`null`, good, good, models, ""),
		"no estimate":      usageBody(usageMonth, good, strings.Replace(good, "own_connection_estimate", "x", 1), models, ""),
		"a missing number": usageBody(usageMonth, good, usageTotals(`{"micros":5}`, usageNone), models, ""),
		"a negative one":   usageBody(usageMonth, good, usageTotals(amount(-1, 0), usageNone), models, ""),
		"a bad model row":  usageBody(usageMonth, good, good, `[{"model":"m","paid_by":"hepos"}]`, ""),
		"no models":        usageBody(usageMonth, good, good, `null`, ""),
		"a bad rest":       usageBody(usageMonth, good, good, models, `,"other_models":{`+good+`}`),
	} {
		f.answers[spendingRead] = usageCharged + `,"usage":` + usage + `}`

		spending := f.overview()["spending"]
		if _, shown := spending["usage"]; shown || spending["state"] != "ok" || spending["month_usd"] != "0.12" {
			t.Errorf("%s: spending = %v", name, spending)
		}
	}
}

func TestOverviewUsageUntrustedNames(t *testing.T) {
	t.Parallel()

	f := newUsageFixture(t)
	totals := usageTotals(amount(48200000, 0), usageNone)
	f.answers[spendingRead] = usageCharged + `,"usage":` + usageBody(
		usageMonth,
		totals,
		totals,
		`[{"model":"\u001b[31mred\u202e\n`+strings.Repeat(
			"é",
			300,
		)+`","paid_by":"somebody\u001b",`+totals+`}]`,
		"",
	) + `}`

	model := object(list(object(f.overview()["spending"]["usage"])["models"])[0])
	if name := text(model["model"]); !strings.HasPrefix(name, "[31mred é") || len(name) > 200 {
		t.Errorf("model = %q", name)
	}

	if payer, told := model["paid_by"]; told {
		t.Errorf("an unknown payer is shown as %v", payer)
	}

	if out := f.mustRun("", "overview"); strings.ContainsAny(out, "\x1b\u202e") {
		t.Errorf("text = %q", out)
	}
}

// TestOverviewColors: on a terminal the same text has colors and an emoji for
// each section, and still fits. --json never changes.
func TestOverviewColors(t *testing.T) {
	t.Parallel()

	f := newUsageFixture(t)
	totals := usageTotals(amount(4050000, 0), amount(700000, 0))
	f.answers[spendingRead] = usageCharged + `,"usage":` +
		usageBody(usageMonth, totals, totals, "[]", "") + `}`
	f.status[todoRead] = 500

	plain, json := f.mustRun("", "overview"), f.mustRun("", "overview", "--json")

	f.terminal = true
	f.env["TERM"], f.env["COLORTERM"], f.env["LANG"] = "xterm-256color", "truecolor", "en_US.UTF-8"

	out := f.mustRun("", "overview")
	for _, want := range []string{
		"💰 Spending   today: hep\x1b[38;2;134;212;137mos\x1b[m \x1b[1m$0.00\x1b[m · BYOK \x1b[1m~$4.75\x1b[m\n",
		"\n              month: hep", "\x1b[2m~ estimate at list price\x1b[m", "\n✅ Approvals  2 waiting",
		"\n🧠 Brain      128 entries · \x1b[33m4 need attention\x1b[m",
		"\n📋 Todo       \x1b[33mno answer; try again later\x1b[m\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%q", want, out)
		}
	}

	for line := range strings.Lines(out) {
		if width := style.Width(strings.TrimSuffix(line, "\n")); width > 60 && !strings.Contains(line, "https://") {
			t.Errorf("%q takes %d columns", line, width)
		}
	}

	if got := f.mustRun("", "overview", "--json"); got != json {
		t.Errorf("--json on a terminal = %s\nwant %s", got, json)
	}

	f.env["NO_COLOR"] = "1"

	if got := f.mustRun("", "overview"); got != plain || strings.ContainsAny(got, "\x1b💰✅🧠📋") {
		t.Errorf("without colors:\n%q\nwant\n%q", got, plain)
	}
}
