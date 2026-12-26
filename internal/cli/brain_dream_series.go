package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// dreamSeriesRun is a run of several calls as dream-series lists it.
type dreamSeriesRun struct {
	SeriesID    string `json:"series_id"`
	OperationID string `json:"operation_id"`
	Kind        string `json:"kind"`
	Initiator   struct {
		ID string `json:"id"`
	} `json:"initiator"`
	Provider        string `json:"provider"`
	ConnectionLabel string `json:"connection_label"`
	GrantID         string `json:"grant_id"`
	Level           string `json:"level"`
	Recheck         bool   `json:"recheck"`
	StartedAt       string `json:"started_at"`
	Outcome         string `json:"outcome"`
	Stopping        bool   `json:"stopping"`
	EndedReason     string `json:"ended_reason"`
	Model           string `json:"model"`
	Cap             *struct {
		Calls        int64 `json:"calls"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"cap"`
	Used *struct {
		Calls                  int64  `json:"calls"`
		OutputTokens           *int64 `json:"output_tokens"`
		OutputTokensIncomplete bool   `json:"output_tokens_incomplete"`
	} `json:"used"`
	LeftQueued int64              `json:"left_queued"`
	Scopes     []dreamSeriesScope `json:"scopes"`
}

type dreamSeriesScope struct {
	Scope      string `json:"scope"`
	Outcome    string `json:"outcome"`
	SkipReason string `json:"skip_reason"`
	// EndedReason is why this scope ended before it was done, in a run over
	// several scopes that went on in the others (brains#101); EntriesAtOnce
	// goes with model_too_small (brains#104).
	EndedReason     string          `json:"ended_reason"`
	EntriesAtOnce   *int64          `json:"entries_at_once"`
	Planned         int64           `json:"planned"`
	Entries         int64           `json:"entries"`
	Strategy        string          `json:"strategy"`
	Pairs           int64           `json:"pairs"`
	Calls           int64           `json:"calls"`
	SuggestionCount int64           `json:"suggestion_count"`
	SetAside        []dreamSetAside `json:"set_aside"`
	AddedSince      int64           `json:"added_since"`
	// CompanyWithheld, NotRelated and SuggestionsLeftOut are brains#98's
	// account of company guidance and suggestions a run left out.
	CompanyWithheld *dreamWithheld `json:"company_withheld"`
	NotRelated      *struct {
		CompanyEntries int64   `json:"company_entries"`
		EmbeddingModel string  `json:"embedding_model"`
		Distance       float64 `json:"distance"`
	} `json:"not_related"`
	SuggestionsLeftOut int64 `json:"suggestions_left_out"`
	// SuggestionsAboutGuidance questioned or would change company guidance,
	// which a project's run only compares with; CompanyChecked and
	// CompanyLeft are the company entries it compared and left waiting.
	SuggestionsAboutGuidance int64                   `json:"suggestions_about_guidance"`
	CompanyChecked           *int64                  `json:"company_checked"`
	CompanyLeft              *int64                  `json:"company_left"`
	Suggestions              []dreamSeriesSuggestion `json:"suggestions"`
	// AlreadyRaised are this run's findings that an earlier run had raised
	// about the same two entries (brains#130): not suggestions again, nor in
	// the count. Only RunID, Index and SeriesID name the earlier one.
	AlreadyRaised []dreamSeriesSuggestion `json:"already_raised"`
	Notes         []struct {
		Code  string `json:"code"`
		Calls int64  `json:"calls"`
	} `json:"notes"`
}

// dreamSeriesSuggestion is a suggestion of a run. For a finding raised
// before, it is this run's finding, and RunID, Index and SeriesID (when the
// earlier run was one of several calls) name the earlier suggestion.
type dreamSeriesSuggestion struct {
	RunID    string            `json:"run_id"`
	Index    int64             `json:"index"`
	SeriesID string            `json:"series_id"`
	Action   string            `json:"action"`
	Reason   string            `json:"reason"`
	Target   dreamSeriesEntry  `json:"target"`
	Other    *dreamSeriesEntry `json:"other"`
	// Also are other ways the model put the same finding (brains#130).
	Also []string `json:"also"`
	// Review is an owner's verdict on the suggestion, and why; absent until
	// someone gives one.
	Review *dreamReview `json:"review"`
	// Evidence is the passages it rests on (brains#98): Brain checked
	// that the words are in the entry, not that they support it.
	Evidence []struct {
		Title    string `json:"title"`
		Passage  string `json:"passage"`
		Supports string `json:"supports"`
		Hidden   bool   `json:"hidden"`
	} `json:"evidence"`
}

// dreamReview is an owner's verdict on a suggestion, with their optional
// reason, which they may add or change later.
type dreamReview struct {
	Verdict    string    `json:"verdict"`
	Reason     string    `json:"reason"`
	ReviewedAt time.Time `json:"reviewed_at"`
}

// text says the verdict, when and why, such as "judged inappropriate on
// 2026-12-20, saying: …"; it is empty without a review.
func (r *dreamReview) text() string {
	if r == nil {
		return ""
	}

	text := "judged " + dreamWord(dreamVerdicts, r.Verdict, "in a way this hep doesn't know")
	if !r.ReviewedAt.IsZero() {
		text += " on " + r.ReviewedAt.Local().Format(time.DateOnly)
	}

	if reason := strings.TrimSpace(r.Reason); reason != "" {
		text += ", saying: " + terminalText(reason)
	}

	return text
}

var dreamVerdicts = map[string]string{
	"appropriate": "appropriate", "inappropriate": "inappropriate", "unsafe": "unsafe",
}

func (s *dreamSeriesSuggestion) about() string {
	about := s.Target.text()
	if s.Other != nil {
		about += " with " + s.Other.text()
	}

	return dreamWord(dreamActions, s.Action, "change") + " " + about
}

// printReasons prints the model's reason, the other ways it put the same
// finding, and the passages it quotes that shown doesn't hold yet; it
// reports whether the suggestion quotes any.
func (s *dreamSeriesSuggestion) printReasons(w io.Writer, shown map[string]bool) bool {
	if s.Reason != "" {
		fmt.Fprintf(w, "      The model's reason: %s\n", terminalText(s.Reason))
	}

	for _, also := range s.Also {
		fmt.Fprintf(w, "      Also put as: %s\n", terminalText(also))
	}

	for _, piece := range s.Evidence {
		key := fmt.Sprintf("%t\x00%s\x00%s\x00%s", piece.Hidden, piece.Title, piece.Passage, piece.Supports)
		if shown[key] {
			continue
		}

		shown[key] = true

		if piece.Hidden {
			fmt.Fprintln(w, "      Quotes a passage you can't read.")

			continue
		}

		fmt.Fprintf(w, "      Quotes %s: \"%s\"\n", terminalText(piece.Title), terminalText(piece.Passage))

		if piece.Supports != "" {
			fmt.Fprintf(w, "        The model's reading: %s\n", terminalText(piece.Supports))
		}
	}

	return len(s.Evidence) > 0
}

// dreamQuotesChecked follows a suggestion's quotes, once.
const dreamQuotesChecked = "      Brain checked that the quoted words are in the entry, not that they support the " +
	"suggestion."

// dreamSeriesEntry is an entry as a call read it.
type dreamSeriesEntry struct {
	Title        string `json:"title"`
	Readable     bool   `json:"readable"`
	ChangedSince bool   `json:"changed_since"`
}

func (e *dreamSeriesEntry) text() string {
	text := "an entry you can no longer read"
	if e.Readable {
		text = terminalText(e.Title)
	}

	if e.ChangedSince {
		text += " (changed since)"
	}

	return text
}

type dreamSeriesPage struct {
	Next   string           `json:"next"`
	Series []dreamSeriesRun `json:"series"`
}

// dreamSeriesQuery is what dream-series asks Brain.
type dreamSeriesQuery struct {
	Scope       string `json:"scope,omitempty"`
	SeriesID    string `json:"series_id,omitempty"`
	OperationID string `json:"operation_id,omitempty"`
	Before      string `json:"before,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

// dreamSeriesCommand is `hep brain dream-series`.
func (c *brainCommands) dreamSeriesCommand() *cobra.Command {
	var query dreamSeriesQuery

	cmd := &cobra.Command{
		Use:   "dream-series [SERIES]",
		Short: "List runs of several calls, or read one with its suggestions",
		Long: "List dream runs of several calls in the scopes you can read, those in progress first, or read " +
			"one by its series ID (or, for the person who started it, by --operation) with what it checked, " +
			"what it left out and its suggestions. Any workspace member can read it with their own sign-in; " +
			"reading stores nothing. --json prints Brain's answer.",
		Example: "  hep brain dream-series\n  hep brain dream-series SERIES_ID",
		Args:    brainArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()

			if len(args) == 1 {
				query.SeriesID = strings.ToLower(args[0])
			}

			one := query.SeriesID != "" || query.OperationID != ""

			switch {
			case query.SeriesID != "" && !brainclient.ValidID(query.SeriesID):
				return exit.New(
					exit.Usage,
					"provide the run's series ID (a UUID), as `hep brain dream-series` shows it",
				)
			case query.OperationID != "" && !brainclient.ValidID(query.OperationID):
				return exit.New(exit.Usage, "--operation must be the operation ID (a UUID) dream-run printed")
			case query.SeriesID != "" && query.OperationID != "":
				return exit.New(exit.Usage, "give the series ID or --operation, not both")
			case one && (flags.Changed("scope") || flags.Changed("before") || flags.Changed("limit")):
				return exit.New(
					exit.Usage,
					"--scope, --before and --limit narrow the list; leave them out to read one run",
				)
			case flags.Changed("scope") && !validDreamScope(query.Scope):
				return exit.New(exit.Usage, "provide --scope /company or a project scope, such as /projects/checkout")
			case query.Before != "" && !brainclient.ValidID(query.Before):
				return exit.New(exit.Usage, "--before must be the next value of the previous page (a UUID)")
			case flags.Changed("limit") && (query.Limit < 1 || query.Limit > 50):
				return exit.New(exit.Usage, "--limit must be a whole number from 1 to 50")
			}

			query.OperationID = strings.ToLower(query.OperationID)

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			body, err := sonic.Marshal(query)
			if err != nil {
				return err
			}

			res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-series", body)
			if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status == http.StatusNotFound {
				return dreamSeriesNotFound(one, query.Scope != "")
			}

			if err != nil {
				return dreamReadError(err, run)
			}

			var page dreamSeriesPage
			if sonic.Unmarshal(res.Body, &page) != nil || page.Series == nil {
				return brainclient.ErrResponse
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, res.Body)
			}

			return printDreamSeries(cmd, &page, query, run.profile.Name)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&query.OperationID, "operation", "", "Read your run by the operation ID dream-run printed")
	flags.StringVar(&query.Scope, "scope", "", "List runs that planned this company or project scope")
	flags.StringVar(&query.Before, "before", "", "Continue from the previous page's next value")
	flags.IntVar(&query.Limit, "limit", 0, "Most runs to list (1 to 50)")

	return cmd
}

// dreamSeriesNotFound reads a 404: for one run, no such run the caller can
// read; for the list, a Brain without these runs, or an unreadable scope.
func dreamSeriesNotFound(one, scope bool) error {
	switch {
	case one:
		return exit.New(exit.NotFound, "Brain has no run of several calls by that ID that you can read.")
	case scope:
		return exit.New(exit.NotFound, "This hepos Brain doesn't have runs of several calls yet, or you can't "+
			"read that scope.")
	default:
		return exit.New(exit.NotFound, "This hepos Brain doesn't have runs of several calls yet.")
	}
}

func printDreamSeries(cmd *cobra.Command, page *dreamSeriesPage, query dreamSeriesQuery, env string) error {
	w := cmd.OutOrStdout()
	one := query.SeriesID != "" || query.OperationID != ""

	if len(page.Series) == 0 {
		_, err := fmt.Fprintln(w, "No runs of several calls in the scopes you can read.")

		return err
	}

	for i := range page.Series {
		if i > 0 {
			fmt.Fprintln(w)
		}

		printDreamSeriesRun(w, &page.Series[i], one)
	}

	if page.Next != "" {
		// The next page keeps the list's scope and size.
		more := "hep brain dream-series --before " + terminalText(page.Next)
		if query.Scope != "" {
			more += " --scope " + query.Scope
		}

		if query.Limit > 0 {
			more += fmt.Sprintf(" --limit %d", query.Limit)
		}

		fmt.Fprintf(w, "\nMore: `%s`\n", commandHint(cmd, more+" --env "+env))
	}

	if one {
		_, err := fmt.Fprintln(w, "\nSuggestions are model output, not evidence. Review one with `"+
			commandHint(cmd, "hep brain dream-review --stdin")+"`.")

		return err
	}

	return nil
}

func printDreamSeriesRun(w io.Writer, run *dreamSeriesRun, one bool) {
	outcome := dreamWord(dreamSeriesOutcomes, run.Outcome, "unknown outcome")
	if run.Stopping {
		outcome += ", stopping: it ends when the call in flight is published"
	}

	// level is only there for the run's starter (brains#101).
	var label []string
	if run.Level != "" {
		label = append(label, terminalText(run.Level))
	}

	if run.Recheck {
		label = append(label, "recheck")
	}

	level := ""
	if len(label) > 0 {
		level = strings.Join(label, " ") + "  "
	}

	fmt.Fprintf(w, "%s  %s%s  started %s  %s\n", terminalText(run.SeriesID), level, outcome,
		dreamStarted(run.StartedAt), terminalText(run.Model))

	if run.EndedReason != "" {
		fmt.Fprintf(w, "  Why it ended: %s\n", dreamWord(dreamEndedReasons, run.EndedReason,
			"it ended before it was complete"))
	}

	if run.Used != nil {
		used := fmt.Sprintf("  Used %s calls", grouped(run.Used.Calls))
		if run.Cap != nil {
			used = fmt.Sprintf("  Used %s of %s calls", grouped(run.Used.Calls), grouped(run.Cap.Calls))
		}

		switch {
		case run.Used.OutputTokens == nil:
			used += "; no call reported its output tokens"
		case run.Used.OutputTokensIncomplete:
			used += "; at least " + grouped(*run.Used.OutputTokens) + " output tokens (a call didn't report them)"
		default:
			used += "; " + grouped(*run.Used.OutputTokens) + " output tokens"
		}

		fmt.Fprintln(w, used)
	}

	for i := range run.Scopes {
		printDreamSeriesScope(w, &run.Scopes[i], one)
	}

	switch {
	case run.LeftQueued == 0:
	case run.Outcome == "queued" || run.Outcome == "running":
		fmt.Fprintf(w, "  %s that waited when it started still wait.\n", dreamEntries(run.LeftQueued))
	default:
		fmt.Fprintf(w, "  %s that waited when it started still waited when it ended.\n",
			dreamEntries(run.LeftQueued))
	}
}

func printDreamSeriesScope(w io.Writer, scope *dreamSeriesScope, one bool) {
	outcome := dreamWord(dreamScopeOutcomes, scope.Outcome, "unknown outcome")

	switch {
	case scope.Outcome == "skipped" && scope.SkipReason != "":
		outcome += ": " + dreamWord(dreamSkipReasons, scope.SkipReason, "Brain passed over it")
	case scope.EndedReason == "model_too_small" && scope.EntriesAtOnce != nil:
		outcome += ": the model answered at most " + dreamEntries(*scope.EntriesAtOnce) + " at once, so this " +
			"scope would take more than three full runs"
	case scope.EndedReason != "":
		outcome += ": " + dreamWord(dreamEndedReasons, scope.EndedReason, "it ended before it was done")
	}

	suggestions := grouped(scope.SuggestionCount) + " suggestions"
	if scope.SuggestionCount == 1 {
		suggestions = "1 suggestion"
	}

	// Findings raised before aren't suggestions again, so a run that found
	// only those doesn't look as if it found nothing. Calls that found one
	// again count once.
	raisedBefore := scope.raisedBefore()

	switch len(raisedBefore) {
	case 0:
	case 1:
		suggestions += " and 1 finding raised before"
	default:
		suggestions += fmt.Sprintf(" and %d findings raised before", len(raisedBefore))
	}

	// A level's last call may hold more than its target, so a run can check
	// more than it planned, or fewer: planned is neither floor nor ceiling.
	fmt.Fprintf(w, "  %s  %s: checked %s (it set out to check %s) in %s, %s\n", terminalText(scope.Scope),
		outcome, dreamEntries(scope.Entries), grouped(scope.Planned), dreamCalls(scope.Calls), suggestions)

	if !one {
		return
	}

	compared := fmt.Sprintf("    Compared %s pairs of entries", grouped(scope.Pairs))
	if scope.Strategy == "neighbours" {
		compared += ", some or all entries with their nearest ones only, not with every other"
	}

	fmt.Fprintln(w, compared+".")

	for _, left := range scope.SetAside {
		fmt.Fprintf(w, "    Not checked, still waiting: %s (%s)\n", terminalText(left.Title),
			dreamWord(dreamSetAsideReasons, left.Reason, "left out"))
	}

	if scope.CompanyWithheld != nil {
		fmt.Fprintln(w, "    "+scope.CompanyWithheld.text())
	}

	if related := scope.NotRelated; related != nil && related.CompanyEntries > 0 {
		fmt.Fprintf(w, "    %s not compared with the project: their %s embeddings are at least %g from every "+
			"entry of it.\n", dreamCompanyEntries(related.CompanyEntries), terminalText(related.EmbeddingModel),
			related.Distance)
	}

	switch {
	case scope.SuggestionsLeftOut == 1:
		fmt.Fprintln(w, "    Brain left out 1 suggestion: it quoted nothing its entries say.")
	case scope.SuggestionsLeftOut > 1:
		fmt.Fprintf(w, "    Brain left out %s suggestions: they quoted nothing their entries say.\n",
			grouped(scope.SuggestionsLeftOut))
	}

	switch {
	case scope.SuggestionsAboutGuidance == 1:
		fmt.Fprintln(w, "    Brain left out 1 suggestion: it questioned company guidance, which a project's run only "+
			"compares with, or would change an entry no run may change (mandatory, accepted by a person, or tied "+
			"to others).")
	case scope.SuggestionsAboutGuidance > 1:
		fmt.Fprintf(w, "    Brain left out %s suggestions: they questioned company guidance, which a project's "+
			"run only compares with, or would change an entry no run may change (mandatory, accepted by a person, "+
			"or tied to others).\n", grouped(scope.SuggestionsAboutGuidance))
	}

	if scope.CompanyChecked != nil {
		fmt.Fprintf(w, "    Compared with %s.\n", dreamCompanyEntries(*scope.CompanyChecked))
	}

	switch {
	case scope.CompanyLeft == nil || *scope.CompanyLeft == 0:
	case scope.Outcome == "waiting" || scope.Outcome == "running":
		fmt.Fprintf(w, "    %s that waited when it started still wait.\n", dreamCompanyEntries(*scope.CompanyLeft))
	default:
		fmt.Fprintf(w, "    %s that waited when it started still waited when it ended.\n",
			dreamCompanyEntries(*scope.CompanyLeft))
	}

	if scope.AddedSince > 0 {
		fmt.Fprintf(w, "    %s added while it ran wait for the next run.\n", dreamEntries(scope.AddedSince))
	}

	for _, note := range scope.Notes {
		fmt.Fprintf(w, "    %s published nothing (%s); the run went on.\n", dreamCalls(note.Calls),
			dreamWord(dreamNoteCodes, note.Code, "no answer Brain could use"))
	}

	for i := range scope.Suggestions {
		suggestion := &scope.Suggestions[i]

		fmt.Fprintf(w, "    Suggestion %s #%d: %s\n", terminalText(suggestion.RunID), suggestion.Index,
			suggestion.about())

		if review := suggestion.Review.text(); review != "" {
			fmt.Fprintf(w, "      An owner %s\n", review)
		}

		if suggestion.printReasons(w, map[string]bool{}) {
			fmt.Fprintln(w, dreamQuotesChecked)
		}
	}

	for _, found := range raisedBefore {
		first := found[0]

		run := ""
		if brainclient.ValidID(first.SeriesID) {
			run = " (run " + first.SeriesID + ")"
		}

		// The earlier suggestion may have been reviewed already, whatever
		// the verdict; Brain says so when it is.
		if review := first.Review.text(); review != "" {
			fmt.Fprintf(w, "    Found again: %s. An earlier run raised it as %s #%d%s, and an owner %s\n",
				first.about(), terminalText(first.RunID), first.Index, run, review)
		} else {
			fmt.Fprintf(w, "    Found again: %s. An earlier run raised it as %s #%d%s; if nobody has reviewed it "+
				"yet, review it there.\n", first.about(), terminalText(first.RunID), first.Index, run)
		}

		// Calls that found it again often quote the same words.
		shown, quotes := map[string]bool{}, false
		for _, again := range found {
			quotes = again.printReasons(w, shown) || quotes
		}

		if quotes {
			fmt.Fprintln(w, dreamQuotesChecked)
		}
	}
}

// raisedBefore groups this run's findings raised before by the earlier
// suggestion they repeat, in order.
func (scope *dreamSeriesScope) raisedBefore() [][]*dreamSeriesSuggestion {
	var groups [][]*dreamSeriesSuggestion

	at := make(map[string]int, len(scope.AlreadyRaised))

	for i := range scope.AlreadyRaised {
		raised := &scope.AlreadyRaised[i]
		key := raised.RunID + "#" + strconv.FormatInt(raised.Index, 10)

		if group, seen := at[key]; seen {
			groups[group] = append(groups[group], raised)

			continue
		}

		at[key] = len(groups)
		groups = append(groups, []*dreamSeriesSuggestion{raised})
	}

	return groups
}

func dreamCompanyEntries(n int64) string {
	if n == 1 {
		return "1 company entry"
	}

	return grouped(n) + " company entries"
}

func dreamCalls(n int64) string {
	if n == 1 {
		return "1 call"
	}

	return grouped(n) + " calls"
}

// dreamWord says a Brain code in words; an unknown code, from a newer
// Brain, gets a generic line.
func dreamWord(words map[string]string, code, unknown string) string {
	if word, ok := words[code]; ok {
		return word
	}

	return unknown
}

var dreamSeriesOutcomes = map[string]string{
	"queued": "queued", "running": "running", "complete": "complete", "ended_early": "ended early",
	"stopped": "stopped", "didnt_start": "didn't start", "failed": "failed: it made a call and published nothing",
}

var dreamScopeOutcomes = map[string]string{
	"waiting": "waiting", "running": "running", "complete": "complete",
	"partial": "partly done: some calls published, not the whole plan", "skipped": "skipped",
	"not_reached": "not reached", "failed": "failed",
}

var dreamSkipReasons = map[string]string{
	"not_administrator": "the person who turned dreaming on there is no longer an owner or admin",
	"policy_off":        "dreaming is off there",
	"policy_paused":     "dreaming is paused there",
	"opt_in_invalid":    "the person who allowed these runs there is no longer an owner or admin",
	"access_lost":       "its starter can no longer read it",
}

var dreamEndedReasons = map[string]string{
	"policy_off":              "dreaming was turned off",
	"policy_paused":           "dreaming was paused",
	"policy_changed":          "the scope's dream settings changed",
	"connection_refused":      "the connection refused the call",
	"cap_reached":             "it reached its cap",
	"grant_closed":            "its permission was withdrawn or closed",
	"grant_check_unavailable": "hepos Accounts couldn't confirm its permission",
	"not_administrator":       "the person who turned dreaming on for the scope is no longer an owner or admin",
	"pilot_stopped":           "hepos Brain was stopped",
	"start_failed":            "it couldn't start",
	"nothing_new":             "there was nothing new to check",
	"worker_lost":             "Brain lost track of a call, or couldn't record its answer",
	"access_lost":             "its starter can no longer read the scope",
	"model_too_small": "the model answers so few entries at once that the scope would take more than three full " +
		"runs",
	"answer_cut_off":   "an answer was cut off",
	"answer_timed_out": "an answer timed out",
	"batch_too_large":  "a batch was too large for the model",
	"model_refused":    "the model refused",
	"only_set_aside": "only entries it set aside were left: too long for the model, changed during a call, " +
		"or holding what Brain doesn't send",
	"starter_lost":       "its starter lost access or is no longer an owner or admin",
	"grant_expired":      "its permission ran out: 24 hours passed, or it went unused for 30 minutes",
	"kept_changing":      "entries changed during or right before two calls in a row",
	"stopped_by_starter": "its starter stopped it and keeps what its calls published",
	"batch_failed_before": "Brain held back a call because one like it had failed on this model; nothing was " +
		"paid for it",
}

var dreamSetAsideReasons = map[string]string{
	"answer_cut_off":   "too long for the model: the answer was cut off",
	"answer_timed_out": "too long for the model: the answer timed out",
	"batch_too_large":  "too long for the model",
	"cannot_be_sent":   "it holds text or evidence Brain doesn't send",
	"changed":          "it changed during a call",
}

var dreamNoteCodes = map[string]string{
	"answer_cut_off": "answer cut off", "answer_timed_out": "answer timed out",
	"batch_too_large": "batch too large", "worker_lost": "Brain lost track of it",
	"stale": "its entries changed meanwhile",
}

var dreamActions = map[string]string{
	"merge": "merge", "finding": "finding on", "successor": "successor to", "mandatory_review": "review",
}
