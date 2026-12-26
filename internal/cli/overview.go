package cli

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"
	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"
	heptclient "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// OverviewHooks replaces `hep overview`'s limits in tests.
type OverviewHooks struct {
	// Limit replaces how long each section may take.
	Limit time.Duration
}

const (
	overviewSchema = "hep.overview/v1"
	// overviewLimit is how long each section may take. The report is printed
	// an eighth of it later at the latest.
	overviewLimit = 4 * time.Second
	// overviewItems is how many waiting items a section names.
	overviewItems = 5
	// overviewTitle is the most bytes of a title or name.
	overviewTitle = 200
	// overviewActivity is the most Brain changes one page has.
	overviewActivity = 100
)

// The states of a section.
const (
	overviewOK          = "ok"
	overviewSignedOut   = "signed_out"
	overviewUnsupported = "unsupported"
	overviewUnavailable = "unavailable"
)

// overviewReport is what `hep overview --json` prints. A field that was not
// read is absent, so a zero is always the service's own.
type overviewReport struct {
	Schema    string             `json:"schema"`
	Env       string             `json:"env"`
	CheckedAt time.Time          `json:"checked_at"`
	Workspace *overviewWorkspace `json:"workspace,omitempty"`
	Spending  overviewSpending   `json:"spending"`
	Approvals overviewApprovals  `json:"approvals"`
	Brain     overviewBrain      `json:"brain"`
	Todo      overviewTodo       `json:"todo"`
	Registry  overviewRegistry   `json:"registry"`
	MCP       overviewMCP        `json:"mcp"`
	// noWorkspace is a sign-in without a workspace, which no product serves.
	noWorkspace bool
}

type overviewWorkspace struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type overviewSpending struct {
	State string `json:"state"`
	Today string `json:"today_usd,omitempty"`
	// TodayUnpriced and Unpriced count the requests without a known charge,
	// which the amounts leave out.
	TodayUnpriced int64            `json:"today_unpriced_requests,omitempty"`
	Month         string           `json:"month_usd,omitempty"`
	Unpriced      int64            `json:"unpriced_requests,omitempty"`
	Budgets       []overviewBudget `json:"budgets,omitzero"`
	// Usage is the Gateway's own answer, checked, with its model names cleaned.
	Usage *gateway.Usage `json:"usage,omitempty"`
	// Limits are what is left on every limit that can stop the person.
	Limits []usageSource `json:"limits,omitzero"`
	URL    string        `json:"url,omitempty"`
	// month is what Month and Unpriced say, and today what Today and
	// TodayUnpriced do, when the section was read; for the text.
	month, today *gateway.SpendingAmount
}

type overviewBudget struct {
	Name        string     `json:"name"`
	Kind        string     `json:"kind"`
	Period      string     `json:"period,omitempty"`
	UsedPercent *int64     `json:"used_percent,omitempty"`
	Used        string     `json:"used_usd,omitempty"`
	Unpriced    int64      `json:"unpriced_requests,omitempty"`
	Limit       string     `json:"limit_usd,omitempty"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
}

type overviewApprovals struct {
	State   string         `json:"state"`
	Waiting *int           `json:"waiting,omitempty"`
	More    *bool          `json:"more,omitempty"`
	Items   []overviewItem `json:"items,omitzero"`
	URL     string         `json:"url,omitempty"`
}

type overviewItem struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Project   string     `json:"project,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	URL       string     `json:"url,omitempty"`
}

type overviewBrain struct {
	State          string                `json:"state"`
	Entries        *int64                `json:"entries,omitempty"`
	NeedsAttention *int64                `json:"needs_attention,omitempty"`
	Changed        *int                  `json:"changed_7d,omitempty"`
	ChangedMore    *bool                 `json:"changed_7d_more,omitempty"`
	Project        *overviewBrainProject `json:"project,omitempty"`
	URL            string                `json:"url,omitempty"`
}

type overviewBrainProject struct {
	Slug   string `json:"slug"`
	Exists *bool  `json:"exists,omitempty"`
}

type overviewTodo struct {
	State string `json:"state"`
	// Scope is "workspace": all open decisions, not only this person's.
	Scope     string         `json:"scope,omitempty"`
	Decisions *int           `json:"decisions,omitempty"`
	More      *bool          `json:"more,omitempty"`
	Items     []overviewItem `json:"items,omitzero"`
	URL       string         `json:"url,omitempty"`
}

// overviewRegistry counts the skills and subagents with an approved version.
type overviewRegistry struct {
	State     string `json:"state"`
	Skills    *int   `json:"skills,omitempty"`
	Subagents *int   `json:"subagents,omitempty"`
	// More is whether there may be more of either.
	More *bool  `json:"more,omitempty"`
	URL  string `json:"url,omitempty"`
}

// overviewMCP counts the MCP servers the workspace offers that work for the
// person, and those that wait for them.
type overviewMCP struct {
	State     string `json:"state"`
	Connected *int   `json:"connected,omitempty"`
	NeedsYou  *int   `json:"needs_you,omitempty"`
	// More is whether there may be more of either.
	More *bool  `json:"more,omitempty"`
	URL  string `json:"url,omitempty"`
}

func overviewCommand(env *Env) *cobra.Command {
	var envName, project string

	command := &cobra.Command{
		Use:   "overview",
		Short: "Show your spending, waiting approvals, Brain, Todo decisions, Registry and MCP at a glance",
		Long: "Show your own hepos Gateway spending, the approvals waiting for you, Brain, the open Todo " +
			"decisions of your workspace, how many skills and subagents it approved, and which MCP servers wait " +
			"for you. hep reads them at the same time and gives each 4 seconds; one that is " +
			"slow, signed out or missing says so and does not hold back the others. It changes nothing and never " +
			"starts a sign-in. It uses hep's sign-in (`hep login`) only, never a scoped key. " +
			"--project defaults to the project of the checkout's .brain.yaml.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !cmd.Flags().Changed("project") {
				project = overviewProject(env)
			} else if !brainclient.ValidProjectSlug(project) {
				return errBrainProject
			}

			return runOverview(cmd.Context(), env, cmd, envName, project)
		},
	}
	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.Flags().StringVar(&project, "project", "", "Brain project slug (default: the checkout's)")

	return command
}

// overviewProject is the project of the checkout's .brain.yaml, or "" without
// a valid one.
func overviewProject(env *Env) string {
	checkout, err := openBrainCheckout(env)
	if err != nil {
		return ""
	}
	defer checkout.root.Close() //nolint:errcheck // Read-only directory handle.

	config, err := brainCommittedConfig(checkout)
	if err != nil {
		return ""
	}

	return config.Project
}

// overviewRun is one `hep overview`: every read is made as session.
type overviewRun struct {
	env     *Env
	service *gateway.Service
	session *gateway.Session
	profile gateway.Profile
	project string
	now     time.Time
	// ended is set once a read found that the sign-in is gone.
	ended atomic.Bool
}

func runOverview(ctx context.Context, env *Env, cmd *cobra.Command, envName, project string) error {
	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return err
	}

	service, err := newHepService(env, cmd, "", "")
	if err != nil {
		return err
	}

	run := &overviewRun{
		env: env, service: service, profile: profile, project: project, now: service.Now().UTC().Truncate(time.Second),
	}
	report := &overviewReport{Schema: overviewSchema, Env: profile.Name, CheckedAt: run.now}

	// What does not answer in time stays unavailable.
	report.setState(overviewUnavailable)

	return run.gather(ctx, cmd, report)
}

func (r *overviewReport) setState(state string) {
	r.Spending.State, r.Approvals.State, r.Brain.State, r.Todo.State, r.Registry.State, r.MCP.State =
		state, state, state, state, state, state
}

func (r *overviewReport) setLinks(profile gateway.Profile, workspace string) {
	query := url.Values{"section": {"analytics"}, "view": {"plans"}}
	if workspace != "" {
		query.Set("workspace", workspace)
	}

	r.Spending.URL = profile.Console + "/?" + query.Encode()
	r.Approvals.URL = profile.ApprovalsConsole + "/proposals?queue=mine"
	r.Brain.URL = profile.BrainConsole + "/brain"
	r.Todo.URL = profile.TodoConsole + "/inbox"
	r.Registry.URL = profile.RegistryConsole + "/skills?state=approved"
	r.MCP.URL = mcpConsolePage(profile, workspace)
}

// overviewSignIn is hep's stored sign-in as read.
type overviewSignIn struct {
	session *gateway.Session
	err     error
}

// gather reads the sign-in, then every section at once, and prints the report
// when all have answered or the time is up. Nothing after that can hold the
// report back; see settle for what gather still waits for.
func (o *overviewRun) gather(ctx context.Context, cmd *cobra.Command, report *overviewReport) error {
	return gatherSections(ctx, o, report, report.setState, func() error {
		report.setSession(o)

		return o.env.printOverview(cmd, report)
	}, o.spending, o.approvals, o.brain, o.todo, o.registry, o.mcp)
}

// gatherSections is gather for any report: without a sign-in, fail gets every
// section's state; finish prints it.
func gatherSections[R any](
	ctx context.Context, o *overviewRun, report *R, fail func(state string), finish func() error,
	sections ...func(context.Context) func(*R),
) error {
	limit := overviewLimit
	if hooks := o.env.Overview; hooks != nil && hooks.Limit > 0 {
		limit = hooks.Limit
	}

	late := time.NewTimer(limit + limit/8)
	defer late.Stop()

	reading, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var readers sync.WaitGroup
	defer settle(&readers, limit/8)

	answers := make(chan func(*R), len(sections))
	waiting := 0

	// The OS credential store can take any time, for example while it asks the
	// person to unlock it.
	signIns := make(chan overviewSignIn, 1)

	readers.Go(func() {
		session, err := o.service.CurrentSession(o.profile)
		signIns <- overviewSignIn{session: session, err: err}
	})

	select {
	case signIn := <-signIns:
		if signIn.err != nil {
			// Without a sign-in there is nothing to ask any service.
			fail(overviewState(signIn.err))

			break
		}

		o.session, waiting = signIn.session, len(sections)

		for _, section := range sections {
			readers.Go(func() { answers <- section(reading) })
		}
	case <-reading.Done():
	}

	for waiting > 0 {
		select {
		case fill := <-answers:
			fill(report)

			waiting--
		case <-late.C:
			waiting = 0
		case <-ctx.Done():
			waiting = 0
		}
	}

	// What an interrupted run has read is no report.
	if err := ctx.Err(); err != nil {
		return err
	}

	return finish()
}

// setSession names the sign-in's workspace and sets every section's link.
func (r *overviewReport) setSession(o *overviewRun) {
	id := ""
	if o.session != nil {
		id = o.session.Workspace
	}

	r.setLinks(o.profile, id)
	r.Workspace, r.noWorkspace = o.workspace()
}

// workspace is the sign-in's, nil when the sign-in is gone; none is a sign-in
// without one.
func (o *overviewRun) workspace() (workspace *overviewWorkspace, none bool) {
	if o.session == nil || o.ended.Load() {
		return nil, false
	}

	if o.session.Workspace == "" {
		return nil, true
	}

	return &overviewWorkspace{ID: o.session.Workspace, Name: overviewText(o.session.WorkspaceName)}, false
}

// settle waits for readers to stop. One that is renewing the sign-in must
// store the new token before hep ends, or the person would be signed out. Any
// other one that has not stopped after grace is stuck in the OS credential
// store and has nothing to lose: the time is up, so it starts no renewal.
func settle(readers *sync.WaitGroup, grace time.Duration) {
	stopped := make(chan struct{})

	go func() {
		readers.Wait()
		close(stopped)
	}()

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-stopped:
		return
	case <-timer.C:
	}

	poll := time.NewTicker(20 * time.Millisecond)
	defer poll.Stop()

	for exit.Held() {
		select {
		case <-stopped:
			return
		case <-poll.C:
		}
	}
}

// overviewRead calls read with an access token of the sign-in for audience,
// and once more with a new one when the service refuses the cached one.
func overviewRead[T any](
	ctx context.Context, o *overviewRun, audience string, read func(token string) (T, error),
) (T, error) {
	var rejected string

	for {
		minted, err := o.token(ctx, audience, rejected)
		if err != nil {
			var zero T

			// This read or another one may have learned that the sign-in ended.
			if exit.CodeOf(err) == exit.Auth {
				if _, gone := o.service.CurrentSession(o.profile); gone != nil {
					err = gone
					o.ended.Store(overviewState(gone) == overviewSignedOut)
				}
			}

			return zero, err
		}

		answer, err := read(minted.Access.Token)
		if rejected != "" || overviewStatus(err) != http.StatusUnauthorized {
			return answer, err
		}

		rejected = minted.Access.Token
	}
}

// token is an access token of the sign-in for audience other than rejected.
// Mint renews a Gateway token long before it ends, for harnesses that keep it;
// these reads take the stored one while it lasts.
func (o *overviewRun) token(ctx context.Context, audience, rejected string) (*gateway.Minted, error) {
	if rejected == "" {
		if cached, err := o.service.Cached(o.profile, audience, o.session.ID); err != nil || cached != nil {
			return cached, err
		}
	}

	// A store that answered too late must not start a renewal.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return o.service.Mint(ctx, o.profile, audience, o.session.ID, rejected)
}

// overviewStatus is the HTTP status a service refused a read with, or 0.
func overviewStatus(err error) int {
	if refused, ok := errors.AsType[*gateway.SpendingRefused](err); ok {
		return refused.Status
	}

	if problem, ok := errors.AsType[*hepa.Problem](err); ok {
		return problem.Status
	}

	if problem, ok := errors.AsType[*brainclient.Problem](err); ok {
		return problem.Status
	}

	if problem, ok := errors.AsType[*heptclient.Error](err); ok {
		return problem.Status
	}

	if refused, ok := errors.AsType[*registry.CountRefused](err); ok {
		return refused.Status
	}

	if refused, ok := errors.AsType[*gateway.ServersRefused](err); ok {
		return refused.Status
	}

	return 0
}

func overviewState(err error) string {
	if err == nil {
		return overviewOK
	}

	status := overviewStatus(err)

	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return overviewSignedOut
	// hep's reads are fixed, so a service that calls one invalid predates it.
	case unsupportedRoute(status) || status == http.StatusBadRequest:
		return overviewUnsupported
	// Another terminal switched workspaces: the next run reads the new one.
	case status != 0 || errors.Is(err, gateway.ErrSignInChanged):
		return overviewUnavailable
	case exit.CodeOf(err) == exit.Auth:
		return overviewSignedOut
	default:
		return overviewUnavailable
	}
}

func (o *overviewRun) spending(ctx context.Context) func(*overviewReport) {
	read, err := overviewRead(ctx, o, gateway.AudienceGateway, func(token string) (gateway.Spending, error) {
		return o.service.Spending(ctx, o.profile, token)
	})
	out := overviewSpending{State: overviewState(err)}

	if err == nil {
		out.Month, out.Unpriced = overviewUSD(read.Spent), *read.Spent.Unknown

		today := read.Today
		if today == nil {
			today = ownDailySpent(read.Budgets)
		}

		out.month, out.today = read.Spent, today

		if today != nil {
			out.Today, out.TodayUnpriced = overviewUSD(today), *today.Unknown
		}

		out.Budgets = make([]overviewBudget, len(read.Budgets))

		for i := range read.Budgets {
			out.Budgets[i] = overviewBudgetOf(&read.Budgets[i])
		}

		out.Limits = usageSources(read.Limits)

		if out.Usage = read.Usage; out.Usage != nil {
			for i := range out.Usage.Models {
				out.Usage.Models[i].Model = overviewText(out.Usage.Models[i].Model)
			}
		}
	}

	return func(report *overviewReport) { report.Spending = out }
}

// ownDailySpent is today's spending as a daily budget of the person's own
// counts it, for a Gateway that does not tell it otherwise; nil without one.
func ownDailySpent(budgets []gateway.SpendingBudget) *gateway.SpendingAmount {
	for i := range budgets {
		if budgets[i].Period == "day" && !*budgets[i].Shared {
			return budgets[i].Spent
		}
	}

	return nil
}

func overviewBudgetOf(budget *gateway.SpendingBudget) overviewBudget {
	out := overviewBudget{Name: "Yours", Kind: "own", ResetsAt: budget.ResetsAt}

	if _, known := overviewPeriods[budget.Period]; known {
		out.Period = budget.Period
	}

	if *budget.Shared {
		out.Name, out.Kind = "Shared", "shared"
		out.UsedPercent = new(int64(100 - *budget.RemainingPercent))

		return out
	}

	limit := *budget.LimitMicros
	out.Limit, out.Used, out.Unpriced = overviewDollars(limit), overviewUSD(budget.Spent), *budget.Spent.Unknown

	if used, known := budget.Spent.Known(); limit == 0 {
		// A zero budget admits nothing, so it is used up from the start.
		out.UsedPercent = new(int64(100))
	} else if known {
		out.UsedPercent = new(used * 100 / limit)
	}

	return out
}

// overviewUSD is amount in dollars, or "" when no charge is known.
func overviewUSD(amount *gateway.SpendingAmount) string {
	micros, known := amount.Known()
	if !known {
		return ""
	}

	return overviewDollars(micros)
}

// overviewDollars is an amount for programs: no sign and no digit groups.
func overviewDollars(micros int64) string {
	return strconv.FormatInt(micros/1_000_000, 10) + "." + usdFraction(micros)
}

func (o *overviewRun) approvals(ctx context.Context) func(*overviewReport) {
	page, err := overviewRead(ctx, o, gateway.AudienceApprovals, func(token string) (hepa.WaitingPage, error) {
		var httpClient *http.Client
		if o.env.Approvals != nil {
			httpClient = o.env.Approvals.HTTP
		}

		client, err := hepa.New(o.profile.ApprovalsAPI, httpClient,
			func(context.Context) (string, error) { return token, nil })
		if err != nil {
			return hepa.WaitingPage{}, err
		}

		return client.WaitingForMe(ctx)
	})
	out := overviewApprovals{State: overviewState(err)}

	if err == nil {
		out.Waiting, out.More = &page.Total, new(false)

		// The API lists the last changed first: only a whole list has those
		// changed longest ago.
		if !page.More {
			out.Items = o.waitingApprovals(page.Proposals)
		}
	}

	return func(report *overviewReport) { report.Approvals = out }
}

func (o *overviewRun) waitingApprovals(proposals []hepa.Waiting) []overviewItem {
	slices.SortStableFunc(proposals, func(a, b hepa.Waiting) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), strings.Compare(a.ID, b.ID))
	})

	items := make([]overviewItem, 0, min(len(proposals), overviewItems))

	for i := range proposals {
		if len(items) == overviewItems {
			break
		}

		proposal := &proposals[i]
		if !manifest.IsProposalID(proposal.ID) {
			continue
		}

		item := overviewItem{
			ID: proposal.ID, Title: overviewText(proposal.Title), Project: overviewText(proposal.Project),
			URL: o.profile.ApprovalsConsole + "/proposals/" + url.PathEscape(proposal.ID),
		}
		if !proposal.UpdatedAt.IsZero() {
			item.UpdatedAt = new(proposal.UpdatedAt.UTC())
		}

		items = append(items, item)
	}

	return items
}

// brain reads the vault's health, a page of the week's changes and whether
// the project exists. Only the health decides the state: without another
// answer its field is left out.
func (o *overviewRun) brain(ctx context.Context) func(*overviewReport) {
	out, err := overviewRead(ctx, o, gateway.AudienceBrain, func(token string) (overviewBrain, error) {
		var (
			out     overviewBrain
			readers sync.WaitGroup
		)

		client := brainclient.New(o.profile.BrainAPI)

		readers.Go(func() { out.Changed, out.ChangedMore = o.brainChanges(ctx, client, token) })

		if o.project != "" {
			readers.Go(func() { out.Project = o.brainProject(ctx, client, token) })
		}

		var health struct {
			Counts struct {
				Quarantined *int64 `json:"quarantined"`
				Suspended   *int64 `json:"suspended"`
				Contested   *int64 `json:"contested"`
			} `json:"counts"`
			Composition []struct {
				Count int64 `json:"count"`
			} `json:"composition"`
		}

		err := brainJSON(ctx, client, token, http.MethodGet, "/v1/health?limit=1", nil, &health)

		readers.Wait()

		if err != nil {
			return overviewBrain{}, err
		}

		// Each entry is in one row. An item is in one of these three states at
		// most; a quarantined one is no entry, and can be personal.
		if health.Composition != nil {
			out.Entries = new(int64)
			for _, row := range health.Composition {
				*out.Entries += row.Count
			}
		}

		if c := &health.Counts; c.Quarantined != nil && c.Suspended != nil && c.Contested != nil {
			out.NeedsAttention = new(*c.Quarantined + *c.Suspended + *c.Contested)
		}

		return out, nil
	})
	out.State = overviewState(err)

	return func(report *overviewReport) { report.Brain = out }
}

func brainJSON(
	ctx context.Context, client *brainclient.Client, token, method, path string, body []byte, into any,
) error {
	endpoint, ok := brainclient.ParseEndpoint(method, path)
	if !ok {
		return brainclient.ErrResponse
	}

	result, err := client.JSON(ctx, token, endpoint, body)
	if err != nil {
		return err
	}

	if sonic.Unmarshal(result.Body, into) != nil {
		return brainclient.ErrResponse
	}

	return nil
}

// brainChanges counts the shared entries with an event in the last 7 days: an
// edit, a challenge, a suspension or a retirement, for example. more is
// whether there may be others. Both are nil when Brain did not tell.
func (o *overviewRun) brainChanges(
	ctx context.Context, client *brainclient.Client, token string,
) (changed *int, more *bool) {
	body, err := sonic.Marshal(brainActivity{
		Since: o.now.AddDate(0, 0, -7).Format(time.RFC3339), Limit: overviewActivity, Involvement: "readable",
	})
	if err != nil {
		return nil, nil
	}

	var page struct {
		Items []struct {
			ItemID string `json:"item_id"`
		} `json:"items"`
		Next string `json:"next_cursor"`
	}

	// Brain takes this read as a POST with its filters in the body.
	if brainJSON(ctx, client, token, http.MethodPost, "/v1/activity", body, &page) != nil || page.Items == nil {
		return nil, nil
	}

	entries := make(map[string]struct{}, len(page.Items))
	for _, item := range page.Items {
		entries[item.ItemID] = struct{}{}
	}

	return new(len(entries)), new(page.Next != "")
}

func (o *overviewRun) brainProject(
	ctx context.Context, client *brainclient.Client, token string,
) *overviewBrainProject {
	project := &overviewBrainProject{Slug: o.project}

	var directory struct{}

	err := brainJSON(ctx, client, token, http.MethodGet, "/v1/vault/projects/"+o.project+"/?limit=1", nil, &directory)
	if err == nil || overviewStatus(err) == http.StatusNotFound {
		project.Exists = new(err == nil)
	}

	return project
}

// todo reads the workspace's open decisions. Todo shows the ones a person can
// answer only to its console (GET /v1/inbox refuses hep's sign-in).
func (o *overviewRun) todo(ctx context.Context) func(*overviewReport) {
	page, err := overviewRead(ctx, o, gateway.AudienceTodo, func(token string) (heptclient.Leans, error) {
		client, _ := todoClientWithCredential(o.env, o.profile, token, false)

		page, err := client.Search(ctx, heptclient.SearchQuery{
			Filter: heptclient.Filter{Assignee: "any"}, Kind: heptclient.KindDecision, Status: "open",
		}, 0)
		if err == nil && page.Items == nil {
			err = errors.New("unreadable response from Todo")
		}

		return page, err
	})
	out := overviewTodo{State: overviewState(err)}

	if err == nil {
		out.Scope, out.Decisions, out.More = "workspace", new(len(page.Items)), new(page.Next != 0)

		// As for approvals: the last changed come first.
		if page.Next == 0 {
			out.Items = o.openDecisions(page.Items)
		}
	}

	return func(report *overviewReport) { report.Todo = out }
}

func (o *overviewRun) openDecisions(decisions []heptclient.Lean) []overviewItem {
	items := make([]overviewItem, 0, min(len(decisions), overviewItems))

	for i := range slices.Backward(decisions) {
		if len(items) == overviewItems {
			break
		}

		id := overviewText(decisions[i].ID)
		if id == "" || id != decisions[i].ID {
			continue
		}

		// No link: for a decision somebody else must answer, the console says
		// that it is no longer waiting.
		items = append(items, overviewItem{ID: id, Title: overviewText(decisions[i].Title)})
	}

	return items
}

// registry counts what the workspace approved, as registry.Client.List lists it
// for an install: a skill or subagent whose latest version waits for review still counts
// by an earlier approved one.
func (o *overviewRun) registry(ctx context.Context) func(*overviewReport) {
	out, err := overviewRead(ctx, o, gateway.AudienceRegistry, func(token string) (overviewRegistry, error) {
		client := &registry.Client{
			HTTP: o.service.HTTP, API: o.profile.Registry, UserAgent: "hep/" + versionString(),
			Holder: "hep's sign-in's access token", Remedy: "check `hep workspaces list`",
			Credential: func(context.Context, []byte) ([]byte, error) { return []byte(token), nil },
		}

		var (
			subagents    int
			moreAgents   bool
			subagentsErr error
			reader       sync.WaitGroup
		)

		reader.Go(func() { subagents, moreAgents, subagentsErr = client.Count(ctx, registry.KindAgent) })

		skills, more, err := client.Count(ctx, registry.KindSkill)

		reader.Wait()

		if err = cmp.Or(err, subagentsErr); err != nil {
			return overviewRegistry{}, err
		}

		return overviewRegistry{Skills: &skills, Subagents: &subagents, More: new(more || moreAgents)}, nil
	})
	out.State = overviewState(err)

	return func(report *overviewReport) { report.Registry = out }
}

// mcp counts the servers the workspace offers, in one read.
func (o *overviewRun) mcp(ctx context.Context) func(*overviewReport) {
	out, err := overviewRead(ctx, o, gateway.AudienceHepm, func(token string) (overviewMCP, error) {
		page, err := o.service.Servers(ctx, o.profile, o.session, token, gateway.ServerSearch{
			Limit: mcpListMax, Workspace: true,
		})
		if err != nil {
			return overviewMCP{}, err
		}

		connected, needsYou := 0, 0

		for i := range page.Servers {
			switch server := &page.Servers[i]; {
			case server.State == mcpConnected:
				connected++
			case mcpNeedsYou(server):
				needsYou++
			}
		}

		return overviewMCP{Connected: &connected, NeedsYou: &needsYou, More: new(page.NextCursor != "")}, nil
	})
	out.State = overviewState(err)

	return func(report *overviewReport) { report.MCP = out }
}

// overviewText makes a name or title somebody else wrote one short line.
func overviewText(text string) string { return clippedLine(text, overviewTitle) }

// clippedLine makes text somebody else wrote one line of at most limit bytes.
func clippedLine(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsGraphic(r):
			return -1
		default:
			return r
		}
	}, text)

	return strings.TrimSpace(gateway.Clean(text, limit))
}
