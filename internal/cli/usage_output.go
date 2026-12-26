package cli

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/style"
)

const (
	// usageLow is the share left, in percent, under which a limit is low, as in
	// the hepos panel and for a budget (overviewNearLimit).
	usageLow = 10
	// usageRounded is the step, in percent, of a rounded share.
	usageRounded = 5
	usageBar     = 10
	usageWeeks   = 53

	usageDay  = 24 * time.Hour
	usageWeek = 7 * usageDay
)

func (env *Env) printUsage(cmd *cobra.Command, report *usageReport) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, report)
	}

	var (
		b  strings.Builder
		st = env.styleOf(cmd.OutOrStdout())
	)

	signIn := writeReportHead(&b, st, report.Env, report.Workspace, report.noWorkspace)

	if failure := stateText(st, report.State, signIn); failure != "" {
		b.WriteString(failure + "\n")
	} else {
		for i := range report.Limits {
			report.Limits[i].write(&b, st, *report.AsOf)
		}

		writeActivity(&b, st, report.Activity)
	}

	b.WriteString(report.URL + "\n")

	_, err := io.WriteString(cmd.OutOrStdout(), b.String())

	return err
}

func (s *usageSource) write(b *strings.Builder, st style.Style, now time.Time) {
	title := []string{st.Named(s.Name)}
	if s.Plan != "" {
		title = append(title, s.Plan+" plan")
	}

	switch {
	case s.Status == gateway.SourceSignedOut:
		title = append(title, st.Warn("signed out"))
	case s.ReadAt != nil:
		title = append(title, st.Note("read "+readAgo(*s.ReadAt, now)))
	}

	fmt.Fprintf(b, "\n%s\n", strings.Join(title, " · "))

	if len(s.Limits) == 0 {
		b.WriteString("  " + st.Note("this key has no credit limit") + "\n")

		return
	}

	names, lefts := make([]string, len(s.Limits)), make([]string, len(s.Limits))
	nameWidth, leftWidth := 0, 0

	for i := range s.Limits {
		names[i], lefts[i] = s.limitName(&s.Limits[i]), leftText(&s.Limits[i])
		nameWidth, leftWidth = max(nameWidth, style.Width(names[i])), max(leftWidth, style.Width(lefts[i]))
	}

	for i := range s.Limits {
		limit := &s.Limits[i]

		paint := st.Amount

		switch tone := toneOf(limit); tone {
		case toneLow, toneUsed:
			paint = st.Warn
		case toneUnknown, toneNone:
			paint = st.Note
		}

		line := "  " + st.Named(pad(names[i], nameWidth)) + "  " + paint(leftBar(limit)) + "  " +
			paint(pad(lefts[i], leftWidth))
		if notes := s.limitNotes(limit, now); len(notes) > 0 {
			line += "  " + st.Note(strings.Join(notes, ", "))
		}

		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
}

// pad is text with spaces up to width columns.
func pad(text string, width int) string {
	return text + strings.Repeat(" ", max(width-style.Width(text), 0))
}

// tone is what a limit's figure means for the person.
type tone int

const (
	toneOK tone = iota
	toneLow
	toneUsed
	// toneUnknown is never read as used up.
	toneUnknown
	toneNone
)

func toneOf(limit *gateway.Limit) tone {
	switch {
	case limit.Reading == gateway.LimitAvailable:
		return toneOK
	case limit.Reading == gateway.LimitNeverFunded:
		return toneNone
	case *limit.Reached:
		return toneUsed
	case limit.Reading != gateway.LimitRead || limit.LeftPercent == nil:
		return toneUnknown
	case *limit.LeftPercent < usageLow:
		return toneLow
	default:
		return toneOK
	}
}

// leftBar is what is left of 10 parts. Nothing known is no bar, not an empty one.
func leftBar(limit *gateway.Limit) string {
	switch {
	case toneOf(limit) == toneUsed:
		return strings.Repeat("░", usageBar)
	case limit.LeftPercent == nil:
		return strings.Repeat(" ", usageBar)
	default:
		full := int(*limit.LeftPercent+usageBar/2) / usageBar
		if *limit.LeftPercent > 0 {
			full = max(full, 1)
		}

		return strings.Repeat("█", full) + strings.Repeat("░", usageBar-full)
	}
}

func leftText(limit *gateway.Limit) string {
	switch {
	case limit.Reading == gateway.LimitAvailable:
		return "available"
	case limit.Reading == gateway.LimitNeverFunded:
		return "none added"
	case *limit.Reached:
		return "used up"
	case limit.Reading == gateway.LimitNever:
		return "not read yet"
	case limit.Reading == gateway.LimitNotReported && limit.Kind != "key_limit":
		return "not reported"
	case limit.Reading != gateway.LimitRead || limit.LeftPercent == nil:
		return "unknown"
	default:
		return shareText(limit) + " left"
	}
}

// shareText is a known share: at most so much when some charges are not known.
func shareText(limit *gateway.Limit) string {
	left := *limit.LeftPercent
	if *limit.Rounded && left == 0 {
		return "under " + strconv.Itoa(usageRounded) + "%"
	}

	share := strconv.FormatInt(left, 10) + "%"
	if *limit.UnknownCharges > 0 {
		share = "at most " + share
	}

	return share
}

// accountLimits name what stands for limits of a provider that are not known.
var accountLimits = map[string]string{
	"openai": "Plan limits", "anthropic": "Subscription limits", "huggingface": "Monthly credits",
	"openrouter": "Key credit limit",
}

func (s *usageSource) limitName(limit *gateway.Limit) string {
	switch limit.Kind {
	case "window":
		name := windowText(limit.WindowSeconds)
		if models := modelsText(limit.Models); models != "" {
			name += ", " + models
		}

		return name
	case "quota":
		name := "Your " + usagePeriods[limit.Period] + "quota"
		// Several can share a period; their own names then tell them apart.
		if limit.Name != "" && slices.ContainsFunc(s.Limits, func(other gateway.Limit) bool {
			return other.Kind == limit.Kind && other.Period == limit.Period && other.Name != limit.Name
		}) {
			name += ": " + limit.Name
		}

		return name
	case "budget":
		return "Workspace " + usagePeriods[limit.Period] + "budget"
	case "account":
		return first(accountLimits[s.Provider], "Key limits")
	case "key_limit":
		return "Key credit limit"
	case "credits":
		return "hepos credits"
	default:
		return "Limit"
	}
}

var usagePeriods = map[string]string{"day": "daily ", "week": "weekly ", "month": "monthly ", "lifetime": "total "}

func modelsText(models string) string {
	switch models {
	case "", "all":
		return ""
	case "other":
		return "other models"
	default:
		return strings.ToUpper(models[:1]) + models[1:]
	}
}

func windowText(seconds *int64) string {
	switch {
	case seconds == nil:
		return "Usage window"
	case *seconds%86_400 == 0:
		return counted(*seconds/86_400, "day", "days")
	case *seconds%3_600 == 0:
		return counted(*seconds/3_600, "hour", "hours")
	default:
		return counted(max((*seconds+30)/60, 1), "minute", "minutes")
	}
}

// limitNotes say when the limit resets, or why it has no figure.
func (s *usageSource) limitNotes(limit *gateway.Limit, now time.Time) []string {
	var notes []string

	switch {
	case s.Status == gateway.SourceSignedOut:
		return []string{"sign in to " + s.Name + " again to read it"}
	case limit.Reading == gateway.LimitNever && s.Provider == "openrouter":
		return []string{"shows after hepos next checks the key"}
	case limit.Reading == gateway.LimitNever:
		return []string{"shows after your next request on it"}
	case limit.Reading == gateway.LimitNeverFunded:
		return []string{"requests hepos charges for are refused"}
	case limit.Reading == gateway.LimitNotReported:
		return []string{s.Name + " did not say"}
	case limit.Reading == gateway.LimitResetPassed:
		return []string{"not read since it reset"}
	case limit.Reading != gateway.LimitRead:
		return nil
	}

	if limit.LeftMicros != nil && limit.LimitMicros != nil {
		notes = append(notes, shortUSD(overviewDollars(*limit.LeftMicros))+" of "+
			shortUSD(overviewDollars(*limit.LimitMicros)))
	}

	if unknown := *limit.UnknownCharges; unknown > 0 {
		notes = append(notes, counted(unknown, "charge", "charges")+" not known")
	}

	if *limit.Reached && limit.Action == "fallback" {
		notes = append(notes, "another model is used if one fits")
	}

	switch {
	case limit.ResetsAt != nil:
		notes = append(notes, "resets "+localTime(*limit.ResetsAt, now))
	case limit.Kind == "window":
		notes = append(notes, "reset not known")
	}

	return notes
}

// localTime is when at is on the person's clock: with the day unless it is
// today, and with the date when it is a week away or more.
func localTime(at, now time.Time) string {
	at, now = at.Local(), now.Local()

	switch {
	case at.Format(time.DateOnly) == now.Format(time.DateOnly):
		return at.Format("15:04")
	case at.Sub(now) < 6*usageDay:
		return at.Format("Mon 15:04")
	default:
		return at.Format("2 Jan 15:04")
	}
}

func readAgo(at, now time.Time) string {
	switch age := now.Sub(at); {
	case age < time.Minute:
		return "just now"
	case age < time.Hour:
		return strconv.Itoa(int(age/time.Minute)) + " min ago"
	case age < 2*usageDay:
		return strconv.Itoa(int(age/time.Hour)) + " h ago"
	default:
		return strconv.Itoa(int(age/usageDay)) + " days ago"
	}
}

// usageOld is the age from which a figure gives way to those of other sources.
const usageOld = usageDay

// leftSummary is the limit that stops the person first of each subscription or
// key of their own, the one with the least left first, as in the hepos panel.
// What hepos itself limits is part of the spending. A source without a figure is
// left out, and one with an old figure when another has a newer one.
func leftSummary(sources []usageSource, st style.Style, now time.Time) []string {
	type entry struct {
		limit  *gateway.Limit
		source *usageSource
	}

	find := func(old bool) []entry {
		var found []entry

		for i := range sources {
			source := &sources[i]
			if source.Provider == heposSource || source.Status == gateway.SourceSignedOut {
				continue
			}

			counts := slices.DeleteFunc(slices.Clone(source.Limits), func(l gateway.Limit) bool {
				return source.isOld(&l, now) != old
			})

			// Used up for every model says more than used up for some.
			every := slices.DeleteFunc(slices.Clone(counts), func(l gateway.Limit) bool {
				return !*l.Reached || modelsText(l.Models) != ""
			})

			if limit := cmp.Or(tightest(every), tightest(counts)); limit != nil {
				found = append(found, entry{limit, source})
			}
		}

		slices.SortStableFunc(
			found,
			func(a, b entry) int { return cmp.Compare(shareLeft(a.limit), shareLeft(b.limit)) },
		)

		return found
	}

	found, age := find(false), ""
	if len(found) == 0 {
		if found = find(true); len(found) > 0 {
			found = found[:1]
			age = ", read " + readAgo(*found[0].source.readAt(found[0].limit), now)
		}
	}

	parts := make([]string, len(found))

	for i, e := range found {
		name, of := st.Named(e.source.Name), limitShare(e.limit)

		switch toneOf(e.limit) {
		case toneUsed:
			parts[i] = name + " " + st.Warn(of+" used up")
		case toneLow:
			parts[i] = name + " " + st.Warn(shareText(e.limit)) + " of " + of
		default:
			parts[i] = name + " " + st.Amount(shareText(e.limit)) + " of " + of
		}

		parts[i] += age
	}

	return parts
}

func (s *usageSource) readAt(limit *gateway.Limit) *time.Time { return cmp.Or(limit.ReadAt, s.ReadAt) }

// isOld is whether the figure of limit is older than usageOld. A limit that is
// used up until a reset to come is so at any age.
func (s *usageSource) isOld(limit *gateway.Limit, now time.Time) bool {
	at := s.readAt(limit)

	return at != nil && now.Sub(*at) > usageOld && (!*limit.Reached || limit.ResetsAt == nil)
}

// shareLeft orders limits by what is left, a used-up one first.
func shareLeft(limit *gateway.Limit) int64 {
	if *limit.Reached {
		return -1
	}

	return *limit.LeftPercent
}

// tightest is the limit with the least left of those with a figure; a used-up
// one comes first, and of equals the one that takes longest to reset. nil when
// none has a figure.
func tightest(limits []gateway.Limit) *gateway.Limit {
	var best *gateway.Limit

	later := func(a, b *gateway.Limit) bool {
		return b.ResetsAt != nil && (a.ResetsAt == nil || a.ResetsAt.After(*b.ResetsAt))
	}

	for i := range limits {
		limit := &limits[i]
		if t := toneOf(limit); t == toneUnknown || t == toneNone || t != toneUsed && limit.LeftPercent == nil {
			continue
		}

		if best == nil || cmp.Or(cmp.Compare(shareLeft(limit), shareLeft(best)), boolCompare(later(limit, best))) < 0 {
			best = limit
		}
	}

	return best
}

// boolCompare is -1 when first comes first.
func boolCompare(first bool) int {
	if first {
		return -1
	}

	return 0
}

// limitShare is a limit as what a share is of.
func limitShare(limit *gateway.Limit) string {
	switch limit.Kind {
	case "window":
		window := strings.ToLower(windowText(limit.WindowSeconds))
		if limit.WindowSeconds == nil {
			window = "its window"
		} else if time.Duration(*limit.WindowSeconds) == usageWeek/time.Second {
			window = "the week"
		}

		if models := modelsText(limit.Models); models != "" {
			window += " for " + models
		}

		return window
	case "key_limit":
		return "its credit limit"
	case "quota":
		return "your " + usagePeriods[limit.Period] + "quota"
	case "budget":
		return "the " + usagePeriods[limit.Period] + "budget"
	case "credits":
		return "credits"
	default:
		return "its limit"
	}
}

// ---------------------------------------------------------------- activity

func writeActivity(b *strings.Builder, st style.Style, a *gateway.UsageActivity) {
	title := "Last 365 days"
	if a.RecordedFrom > a.From {
		title = "Since " + dateText(a.RecordedFrom)
	}

	fmt.Fprintf(b, "\n%s\n", title)

	if len(a.Days) == 0 {
		b.WriteString("  " + st.Note("no requests") + "\n")

		return
	}

	var (
		requests, charged, chargedUnknown, byok, byokUnknown int64
		busiest                                              = &a.Days[0]
	)

	for i := range a.Days {
		day := &a.Days[i]
		requests += day.Requests
		charged, chargedUnknown = charged+*day.Charged.Micros, chargedUnknown+*day.Charged.Unknown
		byok, byokUnknown = byok+*day.BYOK.Micros, byokUnknown+*day.BYOK.Unknown

		if day.Requests > busiest.Requests {
			busiest = day
		}
	}

	fmt.Fprintf(b, "  %s on %s · busiest %s with %s\n", st.Amount(counted(requests, "request", "requests")),
		counted(int64(len(a.Days)), "day", "days"), dateText(busiest.Day), grouped(busiest.Requests))

	text, marks := costText(st, "", charged, chargedUnknown, &requests)
	fmt.Fprintf(b, "  %s %s", st.Hepos(), text)

	if byok > 0 || byokUnknown > 0 {
		text, more := costText(st, "~", byok, byokUnknown, &requests)
		marks = costMarks{estimated: more.estimated, partial: marks.partial || more.partial}

		b.WriteString(" · BYOK " + text)
	}

	b.WriteString("\n")

	bars, months := weekBars(a)
	b.WriteString("  " + st.Amount(bars) + "\n  " + st.Note(months) + "\n")

	legend := append([]string{st.Note("each mark is a week's requests")}, marks.legend(st)...)
	b.WriteString("  " + strings.Join(legend, " · ") + "\n")
}

func dateText(day string) string { return usageDate(day).Format("2 Jan 2006") }

// usageDate is a day of a checked activity.
func usageDate(day string) time.Time {
	date, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return time.Time{}
	}

	return date
}

// weekBars are the activity's weeks, the last one ending on its last day: a
// blank for a week from before the records, a dot for one without requests.
// months names them below.
func weekBars(a *gateway.UsageActivity) (bars, months string) {
	const heights = "▁▂▃▄▅▆▇█"

	start := usageDate(a.To).Add(usageDay - usageWeeks*usageWeek)
	week := func(day string) int { return min(max(int(usageDate(day).Sub(start)/usageWeek), 0), usageWeeks-1) }

	var counts [usageWeeks]int64

	for i := range a.Days {
		counts[week(a.Days[i].Day)] += a.Days[i].Requests
	}

	most := slices.Max(counts[:])
	steps := []rune(heights)
	marks := make([]rune, usageWeeks)

	for i, count := range counts {
		switch {
		case count > 0:
			marks[i] = steps[(count*int64(len(steps))+most-1)/most-1]
		case i < week(a.RecordedFrom):
			marks[i] = ' '
		default:
			marks[i] = '·'
		}
	}

	names := []byte(strings.Repeat(" ", usageWeeks))

	for at := start.AddDate(0, 0, 1-start.Day()).AddDate(0, 1, 0); !at.After(usageDate(a.To)); at = at.AddDate(0, 1, 0) {
		if column := week(at.Format(time.DateOnly)); column+3 <= usageWeeks {
			copy(names[column:], at.Format("Jan"))
		}
	}

	return string(marks), strings.TrimRight(string(names), " ")
}
