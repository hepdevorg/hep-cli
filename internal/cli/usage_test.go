package cli_test

import (
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	usageRead    = "GET /v1/session/usage"
	usageAddress = "https://app.llm.qa.hep.dev/?section=usage&workspace=" + acmeWorkspace
	accountEmail = "alex.moreno@example.test"
)

var usageNow = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

func at(offset time.Duration) string { return usageNow.Add(offset).Format(time.RFC3339) }

// wireLimit is a limit as the Gateway sends it, every member present, with
// the members given set.
func wireLimit(members map[string]any) map[string]any {
	limit := map[string]any{
		"id": "l", "kind": "window", "name": nil, "reading": "read", "read_at": nil, "reached": false,
		"window_seconds": nil, "models": nil, "period": nil, "action": nil, "left_percent": nil, "rounded": false,
		"left_micros": nil, "limit_micros": nil, "unknown_charges": 0, "resets_at": nil,
	}
	maps.Copy(limit, members)

	return limit
}

func wireSource(provider, status, plan string, limits ...map[string]any) map[string]any {
	source := map[string]any{
		"id":       "c-" + provider,
		"kind":     "connection",
		"provider": provider,
		"name":     "The " + provider + " plan",
		"status":   status,
		"read_at":  at(-4 * time.Minute),
		"account":  nil,
		"limits":   append([]map[string]any{}, limits...),
	}
	if plan != "" {
		source["account"] = map[string]any{"email": accountEmail, "plan": plan}
	}

	return source
}

func usageLimits() []map[string]any {
	hepos := wireSource("hepos", "active", "",
		wireLimit(map[string]any{
			"kind":            "quota",
			"period":          "month",
			"action":          "hard",
			"name":            "Team default",
			"left_percent":    68,
			"left_micros":     6_800_000,
			"limit_micros":    10_000_000,
			"unknown_charges": 2,
			"resets_at":       at(8 * 24 * time.Hour),
		}),
		wireLimit(map[string]any{"kind": "credits", "reading": "available"}))
	hepos["read_at"] = nil

	return []map[string]any{
		wireSource("anthropic", "active", "Max",
			wireLimit(map[string]any{
				"window_seconds": 18_000, "models": "all", "left_percent": 62, "resets_at": at(72 * time.Minute),
				"read_at": at(-4 * time.Minute),
			}),
			wireLimit(map[string]any{
				"window_seconds": 604_800, "models": "opus", "left_percent": 91, "resets_at": at(68 * time.Hour),
			})),
		wireSource(
			"openai",
			"active",
			"Pro",
			wireLimit(
				map[string]any{
					"window_seconds": 604_800,
					"models":         "all",
					"left_percent":   88,
					"resets_at":      at(69 * time.Hour),
				},
			),
			wireLimit(map[string]any{"window_seconds": 18_000, "models": "all", "reading": "never"}),
		),
		hepos,
	}
}

const usageDays = `[{"day":"2026-10-05","requests":30,"charged":{"micros":0,"unknown":0},"byok":{"micros":0,"unknown":4}},` +
	`{"day":"2026-12-22","requests":1200,"charged":{"micros":120000,"unknown":0},"byok":{"micros":4100000,"unknown":0}},` +
	`{"day":"2026-12-24","requests":220,"charged":{"micros":0,"unknown":0},"byok":{"micros":650000,"unknown":0}}]`

func usageAnswer(t *testing.T, sources any, recordedFrom, days string) string {
	t.Helper()

	return `{"as_of":"` + at(0) + `","sources":` + toJSON(t, sources) + `,"activity":{"from":"2025-12-25",` +
		`"to":"2026-12-24","recorded_from":"` + recordedFrom + `","days":` + days + `}}`
}

func toJSON(t *testing.T, value any) string {
	t.Helper()

	text, err := sonic.ConfigStd.MarshalToString(value)
	if err != nil {
		t.Fatal(err)
	}

	return text
}

func newLimitsFixture(t *testing.T) *overviewFixture {
	t.Helper()

	f := newOverviewFixture(t)
	f.now = func() time.Time { return usageNow }
	f.issuer.offset.Store(int64(time.Until(usageNow)))
	f.login("--replace")

	f.extra[usageRead] = gatewayAudience
	f.answers[usageRead] = usageAnswer(t, usageLimits(), "2026-10-01", usageDays)

	return f
}

const wantLimits = `[{"provider":"anthropic","name":"Claude","plan":"Max","status":"active",` +
	`"read_at":"2026-12-24T11:56:00Z","limits":[` +
	`{"kind":"window","models":"all","window_seconds":18000,"reading":"read","left_percent":62,"rounded":false,` +
	`"reached":false,"unknown_charges":0,"resets_at":"2026-12-24T13:12:00Z","read_at":"2026-12-24T11:56:00Z"},` +
	`{"kind":"window","models":"opus","window_seconds":604800,"reading":"read","left_percent":91,"rounded":false,` +
	`"reached":false,"unknown_charges":0,"resets_at":"2026-12-27T08:00:00Z"}]},` +
	`{"provider":"openai","name":"ChatGPT","plan":"Pro","status":"active","read_at":"2026-12-24T11:56:00Z","limits":[` +
	`{"kind":"window","models":"all","window_seconds":604800,"reading":"read","left_percent":88,"rounded":false,` +
	`"reached":false,"unknown_charges":0,"resets_at":"2026-12-27T09:00:00Z"},` +
	`{"kind":"window","models":"all","window_seconds":18000,"reading":"never","rounded":false,"reached":false,` +
	`"unknown_charges":0}]},` +
	`{"provider":"hepos","name":"hepos","status":"active","limits":[` +
	`{"kind":"quota","name":"Team default","period":"month","action":"hard","reading":"read","left_percent":68,` +
	`"rounded":false,"reached":false,"left_micros":6800000,"limit_micros":10000000,"unknown_charges":2,` +
	`"resets_at":"2027-01-01T12:00:00Z"},` +
	`{"kind":"credits","reading":"available","rounded":false,"reached":false,"unknown_charges":0}]}]`

func TestUsageReport(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)

	want := `{"schema":"hep.usage/v1","env":"qa","checked_at":"2026-12-24T12:00:00Z",` +
		`"workspace":{"id":"` + acmeWorkspace + `","name":"Acme QA"},"state":"ok","as_of":"2026-12-24T12:00:00Z",` +
		`"limits":` + wantLimits + `,"activity":{"from":"2025-12-25","to":"2026-12-24","recorded_from":"2026-10-01",` +
		`"days":` + usageDays + `},"url":"` + usageAddress + `"}` + "\n"

	stdout, stderr, code := f.run("", "usage", "--json")
	if code != 0 || stdout != want {
		t.Errorf("usage --json = %d\n%s\nwant\n%s", code, stdout, want)
	}

	if strings.Contains(stdout+stderr, "@") {
		t.Errorf("the account's address is shown: %s%s", stdout, stderr)
	}

	if got := listOf(&f.received); !slices.Equal(got, []string{usageRead}) {
		t.Errorf("requests = %q", got)
	}
}

func TestUsageText(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)
	local := func(offset time.Duration, layout string) string { return usageNow.Add(offset).Local().Format(layout) }

	// Midnight on this machine's clock can fall before the reset.
	soon := local(72*time.Minute, "15:04")
	if local(0, time.DateOnly) != local(72*time.Minute, time.DateOnly) {
		soon = local(72*time.Minute, "Mon 15:04")
	}

	want := `Acme QA · qa

Claude · Max plan · read 4 min ago
  5 hours       ██████░░░░  62% left  resets ` + soon + `
  7 days, Opus  █████████░  91% left  resets ` + local(68*time.Hour, "Mon 15:04") + `

ChatGPT · Pro plan · read 4 min ago
  7 days   █████████░  88% left      resets ` + local(69*time.Hour, "Mon 15:04") + `
  5 hours              not read yet  shows after your next request on it

hepos
  Your monthly quota  ███████░░░  at most 68% left  $6.80 of $10.00, 2 charges not known, resets ` +
		local(8*24*time.Hour, "2 Jan 15:04") + `
  hepos credits                   available

Since 1 Oct 2026
  1,450 requests on 3 days · busiest 22 Dec 2026 with 1,200
  hepos $0.12 · BYOK ~$4.75+
  ` + strings.Repeat(" ", 40) + `·▁··········█
   Jan Feb  Mar Apr Mar  Jul Aug  Sep Oct Nov  Dec
  each mark is a week's requests · ~ estimate at list price · + at least this much
` + usageAddress + "\n"

	got := f.mustRun("", "usage")

	// The month names are checked by what they stand under.
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i, line := range wantLines {
		if i < len(gotLines) && !strings.HasPrefix(line, "   Jan") && gotLines[i] != line {
			t.Errorf("line %d = %q\nwant %q", i, gotLines[i], line)
		}
	}

	if len(gotLines) != len(wantLines) {
		t.Errorf("usage =\n%s", got)
	}

	bars, months := gotLines[len(gotLines)-5], gotLines[len(gotLines)-4]
	october := strings.Index(months, "Oct")
	before, _, _ := strings.Cut(bars, "▁")

	// 5 October is in the first week that starts in October.
	if busy := len([]rune(before)); october < busy-1 || october > busy {
		t.Errorf("Oct stands at %d, its week at %d:\n%s\n%s", october, busy, bars, months)
	}
}

// TestUsageNeverGuesses: what the Gateway does not know is never a zero or
// used up, in either output.
func TestUsageNeverGuesses(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)

	for name, tc := range map[string]struct {
		status string
		limit  map[string]any
		// text is the limit's line, and left its line in the overview.
		text, left string
	}{
		"used up": {
			limit: map[string]any{"window_seconds": 18_000, "left_percent": 0, "reached": true},
			text:  "5 hours  ░░░░░░░░░░  used up  reset not known", left: "Claude 5 hours used up",
		},
		"almost used up, rounded": {
			limit: map[string]any{"kind": "budget", "period": "day", "left_percent": 0, "rounded": true},
			text:  "Workspace daily budget  ░░░░░░░░░░  under 5% left", left: "Claude under 5% of the daily budget",
		},
		"read without a figure": {
			limit: map[string]any{"window_seconds": 18_000},
			text:  "5 hours              unknown  reset not known", left: "",
		},
		"never read": {
			limit: map[string]any{"kind": "account", "reading": "never"},
			text:  "Subscription limits              not read yet  shows after your next request on it",
			left:  "",
		},
		"reset since": {
			limit: map[string]any{"window_seconds": 18_000, "reading": "reset_passed", "resets_at": at(-time.Hour)},
			text:  "5 hours              unknown  not read since it reset", left: "",
		},
		"not reported": {
			limit: map[string]any{"kind": "key_limit", "reading": "not_reported", "limit_micros": 5_000_000},
			text:  "Key credit limit              unknown  Claude did not say", left: "",
		},
		"a figure from before the sign-in ended": {
			status: "reauthorization_required",
			limit:  map[string]any{"window_seconds": 18_000, "left_percent": 0, "reached": true, "resets_at": at(time.Hour)},
			text:   "5 hours              unknown  sign in to Claude again to read it", left: "",
		},
		"never funded": {
			limit: map[string]any{"kind": "credits", "reading": "never_funded"},
			text:  "hepos credits              none added  requests hepos charges for are refused", left: "",
		},
		"a kind and reading from a newer Gateway": {
			limit: map[string]any{"kind": "seats", "reading": "paused", "left_percent": 0},
			text:  "Limit              unknown", left: "",
		},
	} {
		sources := []map[string]any{wireSource("anthropic", first(tc.status, "active"), "", wireLimit(tc.limit))}
		f.answers[usageRead] = usageAnswer(t, sources, "2025-12-25", "[]")
		f.answers[spendingRead] = usageCharged + `,"limits":` + toJSON(t, sources) + `}`

		if out := f.mustRun("", "usage"); !strings.Contains(out, "\n  "+tc.text+"\n") ||
			!strings.Contains(out, "\nLast 365 days\n  no requests\n") {
			t.Errorf("%s:\n%s\nwant %q", name, out, tc.text)
		}

		out := f.mustRun("", "overview")
		if _, left, shown := strings.Cut(out, "\nLeft       "); shown != (tc.left != "") ||
			shown && !strings.HasPrefix(left, tc.left+"\n") {
			t.Errorf("%s: overview\n%s\nwant %q", name, out, tc.left)
		}

		limit := object(list(object(list(f.overview()["spending"]["limits"])[0])["limits"])[0])
		known := name == "used up" || name == "almost used up, rounded"

		if _, told := limit["left_percent"]; told != known || limit["reached"] != (name == "used up") {
			t.Errorf("%s: limit = %v", name, limit)
		}
	}
}

func first(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}

	return ""
}

// TestOverviewLimits: the overview has the same limits from the spending it
// reads anyway, and names the one of each source that stops the person first.
func TestOverviewLimits(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)
	f.answers[spendingRead] = usageCharged + `,"limits":` + toJSON(t, usageLimits()) + `}`

	stdout := f.mustRun("", "overview", "--json")
	if !strings.Contains(stdout, `"limits":`+wantLimits) || strings.Contains(stdout, "@") {
		t.Errorf("overview --json = %s\nwant limits %s", stdout, wantLimits)
	}

	if slices.Contains(listOf(&f.received), usageRead) {
		t.Error("the overview sent another request for the limits")
	}

	const left = "\nLeft       Claude 62% of 5 hours · ChatGPT 88% of the week\nApprovals "
	if out := f.mustRun("", "overview"); !strings.Contains(out, left) {
		t.Errorf("overview =\n%s\nwant %s", out, left)
	}

	// An older Gateway, and limits hep cannot read, cost nothing else.
	bad := usageLimits()
	bad[0]["limits"] = []map[string]any{wireLimit(map[string]any{"left_percent": 101})}

	for name, limits := range map[string]string{
		"absent": "", "null": `,"limits":null`, "another type": `,"limits":{}`, "impossible": `,"limits":` + toJSON(t, bad),
	} {
		f.answers[spendingRead] = usageCharged + limits + `}`

		spending := f.overview()["spending"]
		if _, told := spending["limits"]; told || spending["state"] != "ok" || spending["month_usd"] != "0.12" {
			t.Errorf("%s: spending = %v", name, spending)
		}

		if out := f.mustRun("", "overview"); strings.Contains(out, "Left") {
			t.Errorf("%s:\n%s", name, out)
		}
	}
}

// TestOverviewLeft: the line names the subscriptions and keys of the person's own
// that have a figure, as the hepos panel does: the least left first, no old
// figure beside a newer one, and nothing that hepos itself limits.
func TestOverviewLeft(t *testing.T) {
	t.Parallel()

	const week, hours = 604_800, 18_000

	f := newLimitsFixture(t)
	claude := func(status string, limits ...map[string]any) map[string]any {
		return wireSource("anthropic", status, "Max", limits...)
	}
	limit := func(seconds, left int, more map[string]any) map[string]any {
		fields := map[string]any{
			"window_seconds": seconds,
			"left_percent":   left,
			"reached":        left == 0,
			"resets_at":      at(time.Hour),
		}
		maps.Copy(fields, more)

		return wireLimit(fields)
	}
	old := map[string]any{"read_at": at(-75 * time.Hour)}
	hepos := wireSource(
		"hepos",
		"active",
		"",
		wireLimit(map[string]any{"kind": "budget", "period": "month", "left_percent": 1}),
	)
	chatGPT := func(left int, more map[string]any) map[string]any {
		return wireSource("openai", "active", "Pro", limit(week, left, more))
	}
	unread := wireSource("openrouter", "active", "", wireLimit(map[string]any{"kind": "key_limit", "reading": "never"}))
	signedOut := wireSource(
		"huggingface",
		"reauthorization_required",
		"",
		wireLimit(map[string]any{"kind": "account", "reading": "never"}),
	)

	for name, tc := range map[string]struct {
		want    string
		sources []map[string]any
	}{
		"as in the design":        {"Claude 62% of 5 hours · ChatGPT 88% of the week", []map[string]any{claude("active", limit(hours, 62, nil)), chatGPT(88, nil), unread, signedOut, hepos}},
		"the least left first":    {"ChatGPT 9% of the week · Claude 62% of 5 hours", []map[string]any{claude("active", limit(hours, 62, nil)), chatGPT(9, nil)}},
		"nobody knows":            {"", []map[string]any{unread, signedOut, hepos}},
		"an old one gives way":    {"ChatGPT 88% of the week", []map[string]any{claude("active", limit(hours, 5, old)), chatGPT(88, nil)}},
		"only old ones":           {"ChatGPT 40% of the week, read 3 days ago", []map[string]any{claude("active", limit(hours, 62, old)), chatGPT(40, old)}},
		"used up until its reset": {"Claude 5 hours used up · ChatGPT 88% of the week", []map[string]any{claude("active", limit(hours, 0, old)), chatGPT(88, nil)}},
		"used up for every model": {
			"Claude 5 hours used up",
			[]map[string]any{claude("active", limit(week, 0, map[string]any{"models": "opus", "resets_at": at(60 * time.Hour)}), limit(hours, 0, nil))},
		},
		"used up for some": {"Claude the week for Opus used up", []map[string]any{claude("active", limit(week, 0, map[string]any{"models": "opus"}), limit(hours, 62, nil))}},
	} {
		f.answers[spendingRead] = usageCharged + `,"limits":` + toJSON(t, tc.sources) + `}`

		_, left, _ := strings.Cut(f.mustRun("", "overview"), "\nLeft       ")
		if left, _, _ = strings.Cut(
			left,
			"\nApprovals",
		); strings.Join(
			strings.Fields(strings.ReplaceAll(left, "\n", " · ")),
			" ",
		) !=
			strings.Join(
				strings.Fields(tc.want),
				" ",
			) {
			t.Errorf("%s: %q, want %q", name, left, tc.want)
		}
	}
}

func TestUsagePrivateAndUntrustedText(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)

	custom := wireSource(
		"custom-70000000-0000-4000-8000-000000000001",
		"active",
		accountEmail,
		wireLimit(map[string]any{
			"kind": "quota", "name": "mine\x1b[31m\u202e", "period": "day", "left_percent": 10,
		}),
	)
	custom["name"] = "Our\x1b[2J\nproxy" + strings.Repeat("é", 300)
	f.answers[usageRead] = usageAnswer(t, []map[string]any{custom}, "2025-12-25", "[]")

	for _, args := range [][]string{{"usage", "--json"}, {"usage"}} {
		stdout, stderr, code := f.run("", args...)
		if code != 0 || strings.ContainsAny(stdout+stderr, "@\x1b\u202e") ||
			!strings.Contains(stdout, "Our[2J proxyé") ||
			strings.Contains(stdout, strings.Repeat("é", 101)) {
			t.Errorf("%q = %d, %q, %q", args, code, stdout, stderr)
		}
	}
}

func TestUsageStates(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)
	good := f.answers[usageRead]

	check := func(name, want, text string) {
		t.Helper()

		var report map[string]any
		if err := sonic.UnmarshalString(f.mustRun("", "usage", "--json"), &report); err != nil {
			t.Fatal(err)
		}

		_, limits := report["limits"]
		_, activity := report["activity"]

		if report["state"] != want || limits || activity || report["url"] == nil {
			t.Errorf("%s: %v", name, report)
		}

		if out := f.mustRun("", "usage"); !strings.Contains(out, text) || strings.Contains(out, "%") {
			t.Errorf("%s: text\n%s", name, out)
		}
	}

	for status, tc := range map[int][2]string{
		http.StatusForbidden:           {"signed_out", "no access with this sign-in"},
		http.StatusNotFound:            {"unsupported", "not offered by the service yet"},
		http.StatusServiceUnavailable:  {"unavailable", "no answer; try again later"},
		http.StatusInternalServerError: {"unavailable", "no answer; try again later"},
	} {
		f.status[usageRead] = status
		check(http.StatusText(status), tc[0], tc[1])
	}

	delete(f.status, usageRead)

	for name, answer := range map[string]string{
		"empty": `{}`, "no sources": strings.Replace(good, `"sources"`, `"other"`, 1),
		"a day before the records": strings.Replace(good, "2026-10-05", "2026-09-05", 1),
		"days out of order":        strings.Replace(good, "2026-12-22", "2026-10-04", 1),
		"a day without a cost":     strings.Replace(good, `"charged":{"micros":0,"unknown":0}`, `"charged":null`, 1),
	} {
		f.answers[usageRead] = answer

		check(name, "unavailable", "no answer; try again later")
	}

	f.answers[usageRead], f.overviewLimit = good, 300*time.Millisecond
	f.hangs[usageRead] = true

	check("a slow answer", "unavailable", "no answer; try again later")

	f.issuer.ended.Store(true)
	f.shift(time.Until(usageNow) + time.Hour)
	f.overviewLimit = 20 * time.Second

	check("an ended sign-in", "signed_out", "hep login --env qa")

	if _, _, code := f.run("", "usage", "--env", "staging"); code != int(exit.Usage) {
		t.Errorf("usage of an unknown environment = %d", code)
	}
}

// TestLowIsUnderTenPercent: one number everywhere, the hepos panel's too: 10%
// left is no warning, 9% is, for a limit and for a budget.
func TestLowIsUnderTenPercent(t *testing.T) {
	t.Parallel()

	f := newLimitsFixture(t)
	f.terminal = true
	f.env["TERM"], f.env["COLORTERM"], f.env["LANG"] = "xterm-256color", "truecolor", "en_US.UTF-8"

	const warned = "\x1b[33m"

	for left, low := range map[int]bool{10: false, 9: true} {
		sources := []map[string]any{wireSource("anthropic", "active", "",
			wireLimit(map[string]any{"window_seconds": 18_000, "models": "all", "left_percent": left}))}
		share := warned + strconv.Itoa(left) + "%"

		f.answers[usageRead] = usageAnswer(t, sources, "2026-10-01", usageDays)
		if out := f.mustRun("", "usage"); strings.Contains(out, share) != low {
			t.Errorf("hep usage with %d%% left:\n%q", left, out)
		}

		f.answers[spendingRead] = `{"period":"month","spent":{"micros":1,"unknown":0},"budgets":[{"shared":false,` +
			`"period":"day","action":"hard","limit_micros":100,"spent":{"micros":` + strconv.Itoa(100-left) +
			`,"unknown":0}}],"limits":` + toJSON(t, sources) + `}`

		out := f.mustRun("", "overview")
		if strings.Contains(out, share) != low {
			t.Errorf("hep overview with %d%% left:\n%q", left, out)
		}

		if strings.Contains(out, warned+strconv.Itoa(100-left)+"% of your daily budget") != low {
			t.Errorf("hep overview with %d%% of a budget used:\n%q", 100-left, out)
		}
	}
}
