package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// dreamLevels are Brain's coverage levels, from the least a run checks to
// the most (brains#86).
var dreamLevels = []string{"minimum", "low", "medium", "high", "maximum"}

func validDreamLevel(level string) bool {
	for _, known := range dreamLevels {
		if level == known {
			return true
		}
	}

	return false
}

type dreamCounts struct {
	Eligible  int64 `json:"eligible"`
	Waiting   int64 `json:"waiting"`
	Breakdown struct {
		Contested    int64 `json:"contested"`
		Changed      int64 `json:"changed"`
		NeverChecked int64 `json:"never_checked"`
	} `json:"breakdown"`
	Kinds struct {
		Decisions int64 `json:"decisions"`
		Learnings int64 `json:"learnings"`
	} `json:"kinds"`
	CompanyToCheck *int64 `json:"company_to_check"`
}

type dreamModelCount struct {
	Model string `json:"model"`
	Count int64  `json:"count"`
}

type dreamBlocked struct {
	Reason string `json:"reason"`
	Count  int64  `json:"count"`
}

type dreamQueueScope struct {
	dreamCounts

	Scope          string            `json:"scope"`
	ScopeID        string            `json:"scope_id"`
	State          string            `json:"state"`
	PersonalOnly   bool              `json:"personal_only"`
	Blocked        []dreamBlocked    `json:"blocked"`
	LastCheckedAt  *string           `json:"last_checked_at"`
	SetAsideModels []dreamModelCount `json:"set_aside_models"`
	// RunningSeriesID is the run of several calls in progress there
	// (brains#101).
	RunningSeriesID *string `json:"running_series_id"`
}

// dreamQueue is Brain's answer to dream-queue: what waits in the scopes the
// caller can read.
type dreamQueue struct {
	RunningSeriesID *string           `json:"running_series_id"`
	NextScope       *string           `json:"next_scope"`
	Scopes          []dreamQueueScope `json:"scopes"`
	Totals          *dreamCounts      `json:"totals"`
}

type dreamPlanScope struct {
	Scope   string `json:"scope"`
	Entries int64  `json:"entries"`
	// CompanyToCheck is the company entries to compare with this project;
	// nil from a Brain that doesn't say.
	CompanyToCheck *int64 `json:"company_to_check"`
	// Calls is 0 when earlier calls already compared what waits (entries
	// then counts them), or when no call is left for the scope: a run then
	// reaches it only if calls are left after every planned one.
	Calls         int64  `json:"calls"`
	Strategy      string `json:"strategy"`
	Pairs         int64  `json:"pairs"`
	PairsTooLarge int64  `json:"pairs_too_large"`
	ScopeID       string `json:"scope_id"`
	// ContextEntriesAtMost is how many company entries the run's calls may
	// send to the model as guidance, as the company is now (brains#98); nil
	// from a Brain without it.
	ContextEntriesAtMost *int64 `json:"context_entries_at_most"`
	// ModelLimit: the requested model takes this scope only in many small
	// calls (brains#104).
	ModelLimit *dreamModelSize `json:"model_limit"`
}

// companyText says what company decisions and learnings may go to the model
// with a project's calls, which starting the run allows: the count covers the
// company as it is now, and each call reads it again. "" for the company
// itself and for a Brain that doesn't say.
func (p *dreamPlan) companyText() string {
	var (
		parts []string
		some  bool
	)

	for _, scope := range p.Scopes {
		if scope.Scope == "/company" || scope.ContextEntriesAtMost == nil {
			continue
		}

		most := *scope.ContextEntriesAtMost
		some = some || most > 0
		// Each project gets the company's guidance on its own: per project,
		// never summed.
		parts = append(parts, dreamCompanyEntries(most)+" for "+terminalText(scope.Scope))
	}

	const later = "entries accepted meanwhile, or dreaming turned on for the company, "

	switch {
	case len(parts) == 0:
		return ""
	case !some:
		return "None as the company is now; " + later + "can be sent to the model as guidance. Starting the run " +
			"allows it."
	default:
		return "The calls may send up to " + strings.Join(parts, ", ") + " to the model as guidance, as the " +
			"company is now; " + later + "can add to them. Starting the run allows it."
	}
}

type dreamSetAside struct {
	ItemID string `json:"item_id"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

// dreamPlan is one coverage level of dream-estimate.
type dreamPlan struct {
	Entries         int64            `json:"entries"`
	CompanyToCheck  *int64           `json:"company_to_check"`
	Scopes          []dreamPlanScope `json:"scopes"`
	Calls           int64            `json:"calls"`
	Allowance       int64            `json:"allowance"`
	MaxCalls        int64            `json:"max_calls"`
	MaxOutputTokens int64            `json:"max_output_tokens"`
	InputTokens     int64            `json:"input_tokens"`
	LeftQueued      int64            `json:"left_queued"`
	LeftByScope     []struct {
		Scope    string          `json:"scope"`
		Left     int64           `json:"left"`
		SetAside []dreamSetAside `json:"set_aside"`
		// ModelTooSmall: no run on the requested model takes this scope.
		ModelTooSmall *dreamModelSize `json:"model_too_small"`
	} `json:"left_by_scope"`
	CoversPlan bool `json:"covers_plan"`
	// ProbeCalls are calls that only find out which entry earlier failed
	// calls are about (brains#100); a Brain without them plans none.
	ProbeCalls int64 `json:"probe_calls"`
	// MayTakeMore is nil only from a Brain that doesn't tell, which only
	// the estimate's reading accepts.
	MayTakeMore     *bool  `json:"may_take_more"`
	PlanFingerprint string `json:"plan_fingerprint"`
}

type dreamEstimate struct {
	Levels          map[string]*dreamPlan `json:"levels"`
	CompanyWithheld *dreamWithheld        `json:"company_withheld"`
	// PassedOver is nil from a Brain before runs over several scopes
	// (brains#101).
	PassedOver *dreamPassedOver `json:"passed_over"`
}

// dreamPassedOver are scopes every level leaves out, because a run is in
// progress there.
type dreamPassedOver []struct {
	Scope  string `json:"scope"`
	Reason string `json:"reason"`
}

func (p *dreamPassedOver) lines() []string {
	if p == nil {
		return nil
	}

	lines := make([]string, 0, len(*p))

	for _, passed := range *p {
		why := "Brain left it out"
		if passed.Reason == "in_progress" {
			why = "a run is in progress there"
		}

		lines = append(lines, terminalText(passed.Scope)+": "+why+".")
	}

	return lines
}

// dreamModelSize is how a model fared with a scope (brains#104): the most
// entries it answered in one call, not an exact limit.
type dreamModelSize struct {
	EntriesAtOnce int64  `json:"entries_at_once"`
	CallsAtLeast  *int64 `json:"calls_at_least"`
}

func (s *dreamModelSize) text(model string) string {
	calls := "it can't take two entries at once"
	if s.CallsAtLeast != nil {
		calls = "finishing it takes at least " + dreamCalls(*s.CallsAtLeast) + ", over as many runs as that needs"
	}

	return terminalText(model) + " answered at most " + dreamEntries(s.EntriesAtOnce) + " at once; " + calls
}

// modelLimits are the scopes the model takes only in many small calls, by
// a run of at most calls; starting the run with them shown is the
// permission to make them.
func (p *dreamPlan) modelLimits(model string, calls int64) []string {
	var lines []string

	for _, scope := range p.Scopes {
		if scope.ModelLimit != nil {
			lines = append(lines, fmt.Sprintf("%s: many small calls: %s. The run makes at most %s; "+
				"starting it allows them.", terminalText(scope.Scope), scope.ModelLimit.text(model), dreamCalls(calls)))
		}
	}

	return lines
}

// dreamWithheld is brains#98's company guidance left out of a project's
// comparison, because dreaming is off or paused for the company. reason is
// given to owners and admins only.
type dreamWithheld struct {
	Reason string `json:"reason"`
}

func (w *dreamWithheld) text() string {
	why := map[string]string{"off": "dreaming is off for the company", "paused": "dreaming is paused for the " +
		"company"}[w.Reason]
	if why == "" {
		why = "dreaming isn't on for the company"
	}

	return "Not compared with company decisions and learnings: " + why + "."
}

// dreamEstimateRequest is what dream-estimate asks Brain.
type dreamEstimateRequest struct {
	Scope   string `json:"scope,omitempty"`
	Recheck bool   `json:"recheck,omitempty"`
	Model   string `json:"model,omitempty"`
	// ModelMaxOutputTokens goes with Model when hep knows the limit, the
	// value dream-run sends: without it the estimate misses failures of a
	// model whose own limit is low.
	ModelMaxOutputTokens *int64 `json:"model_max_output_tokens,omitempty"`
}

// readDreamQueue reads dream-queue; reading it stores and starts nothing.
func readDreamQueue(cmd *cobra.Command, run *brainRun) (json.RawMessage, *dreamQueue, error) {
	res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-queue", []byte(`{}`))
	if err != nil {
		return nil, nil, dreamReadError(err, run)
	}

	var queue dreamQueue
	if sonic.Unmarshal(res.Body, &queue) != nil || !completeQueue(res.Body, &queue) {
		return nil, nil, errDreamQueueIncomplete
	}

	return res.Body, &queue, nil
}

// readDreamEstimate reads dream-estimate with every level present; reading
// it stores and starts nothing. strict refuses a plan without
// may_take_more, as a run must; a plain reading shows the plan and says it
// isn't told.
func readDreamEstimate(
	cmd *cobra.Command, run *brainRun, request dreamEstimateRequest, strict bool,
) (json.RawMessage, *dreamEstimate, error) {
	body, err := sonic.Marshal(request)
	if err != nil {
		return nil, nil, err
	}

	res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-estimate", body)

	// A Brain from before model_max_output_tokens refuses the whole body as
	// invalid_request; hep sends the field only in range, so it is the
	// field it doesn't take. That Brain plans without the limit anyway.
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && request.ModelMaxOutputTokens != nil &&
		problem.Status == http.StatusBadRequest && problem.Code == "invalid_request" {
		request.ModelMaxOutputTokens = nil

		return readDreamEstimate(cmd, run, request, strict)
	}

	if err != nil {
		return nil, nil, dreamEstimateError(err, run, request)
	}

	var estimate dreamEstimate
	if sonic.Unmarshal(res.Body, &estimate) != nil || !completeEstimate(res.Body, &estimate, strict) {
		return nil, nil, errDreamEstimateIncomplete
	}

	return res.Body, &estimate, nil
}

// errDreamEstimateIncomplete is an estimate missing a field Brain's contract
// requires: an unknown plan is never shown or run as zero.
var errDreamEstimateIncomplete = exit.New(exit.Failure, "hepos Brain's estimate is incomplete, so hep can't "+
	"say what a run would check or cost. Nothing was started; try again later.")

// errDreamQueueIncomplete is the same for the queue.
var errDreamQueueIncomplete = exit.New(exit.Failure, "hepos Brain's queue is incomplete, so hep can't say what "+
	"waits. Nothing was started; try again later.")

// Required fields of brains#86's DreamPlan, its scopes and left_by_scope;
// target and company_to_check may be null, the others may not.
var (
	dreamPlanKeys = []string{
		"entries", "scopes", "calls", "allowance", "max_calls", "max_output_tokens",
		"input_tokens", "left_queued", "left_by_scope", "covers_plan", "plan_fingerprint",
	}
	dreamPlanScopeKeys = []string{
		"scope", "scope_id", "entries", "strategy", "pairs", "pairs_too_large",
		"context_entries", "calls", "input_tokens",
	}
	dreamLeftKeys       = []string{"scope", "scope_id", "left"}
	dreamCountKeys      = []string{"eligible", "waiting", "breakdown", "kinds"}
	dreamQueueScopeKeys = []string{"scope", "scope_id", "state", "personal_only", "blocked", "set_aside_models"}
)

// hasKeys reports an object with each key present and not null, and each
// of nullable present.
func hasKeys(raw json.RawMessage, keys []string, nullable ...string) bool {
	var object map[string]json.RawMessage
	if sonic.Unmarshal(raw, &object) != nil || object == nil {
		return false
	}

	for _, key := range keys {
		if value, ok := object[key]; !ok || string(value) == "null" {
			return false
		}
	}

	for _, key := range nullable {
		if _, ok := object[key]; !ok {
			return false
		}
	}

	return true
}

// eachHasKeys applies hasKeys to every object in the array at field.
func eachHasKeys(raw json.RawMessage, field string, keys []string, nullable ...string) bool {
	var object map[string]json.RawMessage
	if sonic.Unmarshal(raw, &object) != nil {
		return false
	}

	var items []json.RawMessage
	if sonic.Unmarshal(object[field], &items) != nil || items == nil {
		return false
	}

	for _, item := range items {
		if !hasKeys(item, keys, nullable...) {
			return false
		}
	}

	return true
}

func completeEstimate(body json.RawMessage, estimate *dreamEstimate, strict bool) bool {
	keys := dreamPlanKeys
	if strict {
		keys = append(slices.Clip(keys), "may_take_more")
	}

	var raw struct {
		Levels map[string]json.RawMessage `json:"levels"`
	}
	if sonic.Unmarshal(body, &raw) != nil {
		return false
	}

	for _, level := range dreamLevels {
		plan, levelRaw := estimate.Levels[level], raw.Levels[level]
		if plan == nil || !hasKeys(levelRaw, keys, "target", "company_to_check") ||
			!eachHasKeys(levelRaw, "scopes", dreamPlanScopeKeys, "company_to_check") ||
			!eachHasKeys(levelRaw, "left_by_scope", dreamLeftKeys) ||
			plan.MaxCalls != plan.Calls+plan.Allowance || plan.MaxCalls > 0 && plan.MaxOutputTokens < plan.MaxCalls {
			return false
		}

		for _, scope := range plan.Scopes {
			if scope.Strategy != "all_pairs" && scope.Strategy != "neighbours" {
				return false
			}
		}
	}

	return true
}

func completeQueue(body json.RawMessage, queue *dreamQueue) bool {
	var raw struct {
		Totals json.RawMessage `json:"totals"`
	}

	if queue.Scopes == nil || queue.Totals == nil || sonic.Unmarshal(body, &raw) != nil ||
		!hasKeys(body, []string{"scopes", "totals"}, "running_series_id", "next_scope") ||
		!hasKeys(raw.Totals, dreamCountKeys, "company_to_check") ||
		!eachHasKeys(body, "scopes", append(dreamQueueScopeKeys, dreamCountKeys...), "company_to_check",
			"last_checked_at") {
		return false
	}

	for i := range queue.Scopes {
		for _, blocked := range queue.Scopes[i].Blocked {
			if blocked.Reason == "" || blocked.Count < 1 {
				return false
			}
		}
	}

	return true
}

// errDreamNothingQueued is Brain's 409 nothing_queued: no run has anything
// to check, which is an answer, not a failure.
var errDreamNothingQueued = errors.New("nothing waits to be checked")

func dreamReadError(err error, run *brainRun) error {
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Code == "person_token_required" {
		return exit.New(exit.Auth, "Dream runs are read as a person: unset the scoped key and use `hep login "+
			"--env "+run.profile.Name+"`")
	}

	return brainError(err, run.profile.Name)
}

func dreamEstimateError(err error, run *brainRun, request dreamEstimateRequest) error {
	problem, ok := errors.AsType[*brainclient.Problem](err)
	if !ok {
		return err
	}

	where := "in the scopes you can read"
	if request.Scope != "" {
		where = "in " + request.Scope
	}

	switch {
	case problem.Code == "nothing_queued":
		return errDreamNothingQueued
	case problem.Code == "entries_waiting":
		return exit.New(exit.Blocked, "Entries still wait to be checked "+where+"; a recheck plans only when "+
			"nothing waits. Leave out --recheck.")
	case problem.Code == "dream_conflict":
		return exit.New(exit.Conflict, "A run is in progress "+where+"; estimate again when it ends.")
	case problem.Code == "policy_off":
		return exit.New(exit.Blocked, "Dreaming is off for this scope.")
	case problem.Code == "policy_paused":
		return exit.New(exit.Blocked, "Dreaming is paused for this scope.")
	case problem.Code == "not_administrator" || problem.Status == http.StatusForbidden &&
		problem.Code != "person_token_required":
		return exit.New(exit.Auth, "Only workspace owners and admins can see what a run would check.")
	case problem.Status == http.StatusNotFound:
		return exit.New(exit.NotFound, "Brain has no readable scope by that path.")
	default:
		return dreamReadError(err, run)
	}
}

// dreamQueueCommand is `hep brain dream-queue`.
func (c *brainCommands) dreamQueueCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "dream-queue",
		Short: "Count what waits to be dreamed about in the scopes you can read",
		Long: "Count the shared entries that wait for a dream run in each company and project scope you can " +
			"read: never checked, changed since their last check, or contested. It also says which entries no " +
			"run can check as they stand, and which are too long for a model. Any workspace member can read " +
			"it with their own sign-in; reading stores nothing and starts nothing. --json prints Brain's answer.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			raw, queue, err := readDreamQueue(cmd, run)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, raw)
			}

			return printDreamQueue(cmd, queue)
		},
	}
}

func printDreamQueue(cmd *cobra.Command, queue *dreamQueue) error {
	w := cmd.OutOrStdout()

	switch {
	case len(queue.Scopes) == 0:
		fmt.Fprintln(w, "No scope you can read has dreaming on.")
	case queue.NextScope != nil:
		fmt.Fprintf(w, "The next run starts on %s.\n", terminalText(*queue.NextScope))
	default:
		fmt.Fprintln(w, "Nothing waits that a run could start on.")
	}

	if queue.RunningSeriesID != nil {
		fmt.Fprintf(w, "A run is in progress: `%s`.\n",
			commandHint(cmd, "hep brain dream-series "+terminalText(*queue.RunningSeriesID)))
	}

	for i := range queue.Scopes {
		scope := &queue.Scopes[i]
		state := map[string]string{"on": "on", "paused": "paused"}[scope.State]

		if state == "" {
			state = "unknown state"
		}

		if scope.PersonalOnly {
			state += ", runs on a person's own connection only"
		}

		fmt.Fprintf(w, "\n%s (%s)\n", terminalText(scope.Scope), state)
		printDreamCounts(w, &scope.dreamCounts, scope.Scope != "/company")

		for _, blocked := range scope.Blocked {
			fmt.Fprintf(w, "  Not counted as waiting: %s\n", dreamBlockedText(blocked))
		}

		for _, model := range scope.SetAsideModels {
			fmt.Fprintf(w, "  Too long to check on %s: %s (still waiting; another model can check them)\n",
				terminalText(model.Model), dreamEntries(model.Count))
		}

		last := "never"
		if scope.LastCheckedAt != nil {
			last = dreamStarted(*scope.LastCheckedAt)
		}

		fmt.Fprintf(w, "  Last checked: %s\n", last)

		if id := scope.RunningSeriesID; id != nil && brainclient.ValidID(*id) {
			fmt.Fprintf(w, "  A run is in progress here: `%s`\n", commandHint(cmd, "hep brain dream-series "+*id))
		}
	}

	if len(queue.Scopes) > 1 {
		fmt.Fprintln(w, "\nIn all scopes that are on")
		printDreamCounts(w, queue.Totals, false)
	}

	return nil
}

// printDreamCounts writes a scope's or the totals' counts. A project's null
// company count is one Brain doesn't track yet; the company itself, and the
// totals, have none to compare (brains#98).
func printDreamCounts(w io.Writer, counts *dreamCounts, project bool) {
	fmt.Fprintf(w, "  Waiting: %s of %s shared entries (%s contested, %s changed, %s never checked; %s "+
		"decisions, %s learnings)\n", grouped(counts.Waiting), grouped(counts.Eligible),
		grouped(counts.Breakdown.Contested), grouped(counts.Breakdown.Changed),
		grouped(counts.Breakdown.NeverChecked), grouped(counts.Kinds.Decisions), grouped(counts.Kinds.Learnings))

	switch {
	case counts.CompanyToCheck != nil:
		fmt.Fprintf(w, "  Company entries to compare with the project: %s\n", grouped(*counts.CompanyToCheck))
	case project:
		fmt.Fprintln(w, "  Company entries to compare with the project: Brain doesn't track these yet")
	}
}

// companyToCheck is a plan's company entries to compare, 0 when Brain
// doesn't say.
func (p *dreamPlan) companyToCheck() int64 {
	if p.CompanyToCheck == nil {
		return 0
	}

	return *p.CompanyToCheck
}

// planned says what a plan sets out to check. A plan is a careful guess,
// not a floor or a ceiling: a run may check more or fewer.
func (p *dreamPlan) planned() string {
	text := "plans to check " + dreamEntries(p.Entries)
	if company := p.companyToCheck(); company > 0 {
		projects := 0

		for _, scope := range p.Scopes {
			if scope.Scope != "/company" {
				projects++
			}
		}

		text += " and compare " + dreamCompanyEntries(company) + " with the project"
		if projects > 1 {
			text += "s"
		}
	}

	return text + "; it may check more or fewer"
}

func dreamEntries(n int64) string {
	if n == 1 {
		return "1 entry"
	}

	return grouped(n) + " entries"
}

func dreamBlockedText(blocked dreamBlocked) string {
	need := " that need "
	if blocked.Count == 1 {
		need = " that needs "
	}

	switch blocked.Reason {
	case "outside_scope":
		return dreamEntries(blocked.Count) + need + "an entry this scope's runs can't read"
	case "too_many_dependencies":
		return dreamEntries(blocked.Count) + need + "more other entries than one call holds"
	default:
		return dreamEntries(blocked.Count) + " that no run can check as they are"
	}
}

// dreamNotCompared is what a plan leaves unchecked or compares only in
// part, said plainly; queue adds the entries no run can check, for the
// plan's scopes. known is false when the queue doesn't list a planned
// scope, so hep can't tell which of its entries no run can check.
func dreamNotCompared(plan *dreamPlan, queue *dreamQueue, model string) (lines []string, known bool) {
	known = true

	planned := make(map[string]bool, len(plan.Scopes))

	for _, scope := range plan.Scopes {
		planned[scope.ScopeID] = true
		name := terminalText(scope.Scope)

		if scope.Strategy == "neighbours" {
			lines = append(lines, name+": some or all entries are compared with their nearest entries only, not with "+
				"every other ("+grouped(scope.Pairs)+" pairs).")
		}

		if scope.PairsTooLarge > 0 {
			lines = append(lines, fmt.Sprintf("%s: %s pairs of new entries are never compared: no call holds "+
				"both with everything they depend on.", name, grouped(scope.PairsTooLarge)))
		}
	}

	switch {
	case plan.ProbeCalls > 0:
		lines = append(lines, fmt.Sprintf("After failed calls Brain plans carefully: %s only find out which "+
			"entry they were about, and the plan supposes the model takes no larger batches. The run may check "+
			"more.", dreamCalls(plan.ProbeCalls)))
	case plan.Entries == 0 && plan.companyToCheck() == 0 && plan.Calls > 0:
		// After a failure whose cause is known: many small calls, none of
		// them probes.
		lines = append(lines, "After failed calls Brain plans carefully: the plan supposes the model takes no "+
			"larger batches than it has shown. The run may check more.")
	}

	if plan.LeftQueued > 0 {
		lines = append(lines, "About "+dreamEntries(plan.LeftQueued)+" stay queued for a later run.")
	}

	for _, left := range plan.LeftByScope {
		if len(left.SetAside) > 0 {
			lines = append(lines, fmt.Sprintf("%s: %s of them are too long to check on %s; another model can "+
				"check them.", terminalText(left.Scope), grouped(int64(len(left.SetAside))), terminalText(model)))
		}

		if left.ModelTooSmall != nil {
			lines = append(lines, terminalText(left.Scope)+": no run on this model takes it: "+
				left.ModelTooSmall.text(model)+". Another model may.")
		}
	}

	listed := make(map[string]bool, len(queue.Scopes))

	for i := range queue.Scopes {
		scope := &queue.Scopes[i]
		if !planned[scope.ScopeID] {
			continue
		}

		listed[scope.ScopeID] = true

		for _, blocked := range scope.Blocked {
			lines = append(lines, terminalText(scope.Scope)+": "+dreamBlockedText(blocked)+": no run "+
				"checks them as they are.")
		}
	}

	for _, scope := range plan.Scopes {
		if !listed[scope.ScopeID] {
			known = false

			lines = append(lines, terminalText(scope.Scope)+": not known which entries no run can check: "+
				"Brain's queue doesn't list this scope.")
		}
	}

	if !plan.CoversPlan {
		lines = append(lines, "This level needs more calls than one run may make; the run stops at its cap and "+
			"a later run goes on.")
	}

	switch {
	case plan.MayTakeMore == nil:
		lines = append(lines, "This hepos Brain doesn't tell whether finding an entry too long for the model "+
			"could take more calls than planned.")
	case *plan.MayTakeMore:
		lines = append(lines, "A batch of these entries was cut off, timed out or was too large on this model, "+
			"and it isn't known yet which entry is to blame. The plan includes the calls that split it; finding "+
			"a long entry can take more, and the run then stops at its cap.")
	}

	if plan.CompanyToCheck == nil {
		for _, scope := range plan.Scopes {
			if scope.Scope != "/company" {
				lines = append(lines, "Brain doesn't track yet which company entries still need comparing with "+
					"the project.")

				break
			}
		}
	}

	return lines, known
}

// dreamEstimateCommand is `hep brain dream-estimate`.
func (c *brainCommands) dreamEstimateCommand() *cobra.Command {
	var (
		request dreamEstimateRequest
		level   string
	)

	cmd := &cobra.Command{
		Use:   "dream-estimate",
		Short: "See what a run would check and call at each coverage level",
		Long: "See what a dream run would check and how many model calls and tokens it would take at each " +
			"coverage level (minimum, low, medium, high, maximum), over what waits now. Nothing is stored or " +
			"started, and nothing is spent. --scope plans one scope; --model leaves out the entries too long " +
			"to check on that model and counts them; --recheck plans the entries checked longest ago, when " +
			"nothing waits. hep also says what a plan doesn't compare. For workspace owners and admins, with " +
			"their own sign-in. --json prints Brain's answer.",
		Example: "  hep brain dream-estimate --scope /projects/checkout\n" +
			"  hep brain dream-estimate --scope /projects/checkout --model openai/gpt-5.5 --level medium",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()

			switch {
			case flags.Changed("scope") && !validDreamScope(request.Scope):
				return exit.New(exit.Usage, "provide --scope /company or a project scope, such as /projects/checkout")
			case flags.Changed("model") && !printableASCII(request.Model, dreamGrantMaxModel):
				return exit.New(exit.Usage, "--model must be the exact model slug: 1 to 200 printable ASCII characters")
			case flags.Changed("level") && !validDreamLevel(level):
				return exit.New(exit.Usage, "--level must be minimum, low, medium, high or maximum")
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			raw, estimate, err := readDreamEstimate(cmd, run, request, false)
			if errors.Is(err, errDreamNothingQueued) {
				return printNothingQueued(cmd, request.Scope)
			}

			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, raw)
			}

			_, queue, err := readDreamQueue(cmd, run)
			if err != nil {
				return err
			}

			return printDreamEstimate(cmd, estimate, queue, request, level)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&request.Scope, "scope", "", "Plan one company or project scope, such as /projects/checkout")
	flags.StringVar(&request.Model, "model", "", "Leave out entries too long to check on this model")
	flags.BoolVar(&request.Recheck, "recheck", false, "Plan the entries checked longest ago, when nothing waits")
	flags.StringVar(&level, "level", "", "Show one level: minimum, low, medium, high or maximum")

	return cmd
}

func printNothingQueued(cmd *cobra.Command, scope string) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			NothingQueued bool `json:"nothing_queued"`
		}{true})
	}

	where := "in the scopes you can read"
	if scope != "" {
		where = "in " + scope
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), "Nothing waits to be checked "+where+".")

	return err
}

func printDreamEstimate(
	cmd *cobra.Command, estimate *dreamEstimate, queue *dreamQueue, request dreamEstimateRequest, only string,
) error {
	w := cmd.OutOrStdout()

	what := "What a run would check in the scopes you can read"
	if request.Scope != "" {
		what = "What a run would check in " + request.Scope
	}

	if request.Model != "" {
		what += " on " + terminalText(request.Model)
	}

	if request.Recheck {
		what += ", checking again what was checked longest ago"
	}

	fmt.Fprintln(w, what)

	if estimate.CompanyWithheld != nil {
		fmt.Fprintln(w, estimate.CompanyWithheld.text())
	}

	for _, line := range estimate.PassedOver.lines() {
		fmt.Fprintln(w, "Left out of every level: "+line)
	}

	levels := dreamLevels
	if only != "" {
		levels = []string{only}
	}

	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(table, "Level\tEntries (planned)\tCompany entries\tCalls\tUp to calls\tOutput tokens\t"+
		"Input tokens (estimate)\tLeft queued (about)\t")

	for _, level := range levels {
		plan := estimate.Levels[level]

		company := "-"
		if plan.CompanyToCheck != nil {
			company = grouped(*plan.CompanyToCheck)
		}

		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t\n", level, grouped(plan.Entries), company,
			grouped(plan.Calls), grouped(plan.MaxCalls), grouped(plan.MaxOutputTokens), grouped(plan.InputTokens),
			grouped(plan.LeftQueued))
	}

	if err := table.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(w, "Up to calls includes the calls kept for a batch that must be split. Output tokens is the "+
		"most a run may use.")

	printed := map[string]string{}

	for _, level := range levels {
		plan := estimate.Levels[level]
		if same, ok := printed[plan.PlanFingerprint]; ok {
			fmt.Fprintf(w, "\n%s plans the same run as %s.\n", level, same)

			continue
		}

		printed[plan.PlanFingerprint] = level

		if text := plan.companyText(); text != "" {
			fmt.Fprintf(w, "\nCompany text at %s: %s\n", level, text)
		}

		for _, line := range plan.modelLimits(request.Model, min(plan.MaxCalls, dreamLevelMaxCalls)) {
			fmt.Fprintf(w, "\nSmall calls at %s: %s\n", level, line)
		}

		lines, _ := dreamNotCompared(plan, queue, request.Model)
		if len(lines) == 0 {
			fmt.Fprintf(w, "\n%s compares every pair it plans.\n", level)

			continue
		}

		fmt.Fprintf(w, "\nNot compared at %s:\n", level)

		for _, line := range lines {
			fmt.Fprintln(w, "  "+line)
		}
	}

	level := "LEVEL"
	if only != "" {
		level = only
	}

	// Without --scope the estimate planned every scope, as dream-run
	// without --scope does.
	start := "hep brain dream-run --level " + level
	if request.Scope != "" {
		start = "hep brain dream-run --scope " + request.Scope + " --level " + level
	}

	_, err := fmt.Fprintln(w, "\nReading the estimate spends nothing. To start a run on your own connection: "+
		commandHints(cmd, "`"+start+"`")+".")

	return err
}
