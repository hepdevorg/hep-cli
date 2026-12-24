package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"
	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"
	"github.com/hepdevorg/hep-cli/pkg/byok"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// Run grant bounds (hepaccount ADR 0024) and what hep asks for. The first
// exchange window is fixed at 30 minutes for every client (UX contract B7).
const (
	dreamGrantProduct   = "brains"
	dreamGrantActing    = "brains-acting"
	dreamGrantFirstUse  = 30 * time.Minute
	dreamGrantMaxCalls  = 200
	dreamGrantMaxTokens = 2_000_000
	dreamGrantMaxModel  = 200
	dreamGrantMaxLabel  = 80
	dreamModelsShown    = 20
	dreamAccountsWait   = 20 * time.Second
	// dreamLevelMaxCalls is the most calls a run with a level makes,
	// whatever the scope's own limit (brains#86).
	dreamLevelMaxCalls = 32
)

var errDreamGrantKey = exit.New(exit.Auth, "runs on your own connection need your live sign-in: scoped keys "+
	"(HEP_BRAIN_API_KEY or `hep key store brain`) can't start or stop them; unset the key and use `hep login`")

var errDreamCancelled = exit.New(exit.OK, "cancelled; nothing was started")

type dreamGrantOptions struct {
	scope, connection, model, level string
	recheck                         bool
	maxCalls                        int
	maxOutputTokens                 int64
}

// dreamRun is `hep brain dream-run`: a workspace-model run from --stdin JSON,
// or, with --scope and the run choices, a run on the caller's own connection.
func (c *brainCommands) dreamRun() *cobra.Command {
	var (
		options dreamGrantOptions
		stdin   bool
		yes     bool
	)

	cmd := &cobra.Command{
		Use:   "dream-run",
		Short: "Request a manual dream run on the workspace model or your own connection",
		Long: "Request a manual dream run.\n\n" +
			"On the workspace model (workspace credits pay): pipe scope and a stable operation_id UUID as " +
			"JSON using --stdin.\n\n" +
			"On your own connection (your provider account pays, or a ChatGPT plan or Claude subscription's " +
			"allowance is used; the workspace pays only the hepos request fee): use --scope, and optionally --connection, --model, --max-calls and --max-output-tokens. hep " +
			"lists your connections and their models for anything you leave out, shows a summary, and asks you " +
			"to type `start` every time. It needs an interactive terminal and your own sign-in from the last 15 " +
			"minutes; scoped keys and --yes are refused. The run publishes suggestions only. Your permission " +
			"lapses if the run hasn't used it within 30 minutes and ends within 24 hours; stop it with " +
			"`hep brain dream-stop`.\n\n" +
			"With --level (minimum, low, medium, high or maximum), the run checks what `hep brain " +
			"dream-estimate` plans for that level, a call at a time, up to 32 calls. hep shows the plan's calls, " +
			"tokens and what it doesn't compare before you type `start`; --max-calls and --max-output-tokens " +
			"can only lower its cap. --recheck checks again what was checked longest ago, when nothing waits. " +
			"Leave out --scope to run over every scope the estimate plans at that level, taking turns on one " +
			"cap; stop such a run with `hep brain dream-stop OPERATION_ID`.",
		Example: "  hep brain dream-run --scope /projects/checkout\n" +
			"  hep brain dream-run --scope /company --connection ID --model openai/gpt-5.5 --max-calls 4\n" +
			"  hep brain dream-run --scope /projects/checkout --level medium\n" +
			"  hep brain dream-run --level medium",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			personal := flags.Changed("scope") || flags.Changed("connection") || flags.Changed("model") ||
				flags.Changed("max-calls") || flags.Changed("max-output-tokens") || flags.Changed("level") ||
				flags.Changed("recheck")

			switch {
			case yes:
				return exit.New(exit.Usage, "--yes is not accepted: a run on your own connection needs your "+
					"typed confirmation every time, in a terminal")
			case stdin && personal:
				return exit.New(exit.Usage, "use --stdin for a workspace-model run, or --scope and the run "+
					"choices for a run on your own connection, not both")
			case stdin:
				body, err := c.memoryInput(stdin)
				if err != nil {
					return err
				}

				return c.runDream(cmd, body)
			case !personal:
				return exit.New(exit.Usage, "pipe a workspace-model run request using --stdin, or use --scope "+
					"to run on your own connection")
			}

			if err := options.validate(flags); err != nil {
				return err
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			if run.key != "" {
				return errDreamGrantKey
			}

			if !c.interactive() {
				return exit.New(exit.Blocked, "a run on your own connection needs an interactive terminal: you "+
					"review and confirm it each time")
			}

			launch := &dreamLaunch{c: c, cmd: cmd, run: run, out: cmd.ErrOrStderr(), options: options}

			return launch.start()
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&stdin, "stdin", false, "Read a workspace-model run request as JSON from stdin")
	flags.StringVar(&options.scope, "scope", "", "Run on your own connection for /company or a project scope")
	flags.StringVar(&options.connection, "connection", "", "Your personal connection ID in hepos Gateway")
	flags.StringVar(&options.model, "model", "", "Exact model slug the connection lists")
	flags.IntVar(&options.maxCalls, "max-calls", 0, "Most model calls for this run (up to the scope's limit)")
	flags.Int64Var(&options.maxOutputTokens, "max-output-tokens", 0,
		"Output tokens after which no new call starts; some providers don't limit a single call")
	flags.StringVar(&options.level, "level", "", "Check what dream-estimate plans at this level: minimum, low, "+
		"medium, high or maximum")
	flags.BoolVar(&options.recheck, "recheck", false, "With --level, check again what was checked longest ago")
	flags.BoolVar(&yes, "yes", false, "Not accepted: every run on your own connection needs typed confirmation")
	flags.Lookup("yes").Hidden = true

	return cmd
}

func (o *dreamGrantOptions) validate(flags *pflag.FlagSet) error {
	// A run with a level may leave out --scope: it checks every scope its
	// estimate plans (brains#101).
	if (o.scope != "" || o.level == "") && !validDreamScope(o.scope) {
		return exit.New(exit.Usage, "provide --scope /company or a project scope, such as /projects/checkout, or "+
			"--level alone for every scope its estimate plans")
	}

	if flags.Changed("connection") && uuid.Validate(o.connection) != nil {
		return exit.New(exit.Usage, "--connection must be your connection's ID (a UUID); run without it to choose")
	}

	if flags.Changed("model") && !printableASCII(o.model, dreamGrantMaxModel) {
		return exit.New(exit.Usage, "--model must be the exact model slug: 1 to 200 printable ASCII characters")
	}

	if flags.Changed("max-calls") && (o.maxCalls < 1 || o.maxCalls > dreamGrantMaxCalls) {
		return exit.New(exit.Usage, "--max-calls must be a whole number from 1 to 200")
	}

	if flags.Changed("max-output-tokens") && (o.maxOutputTokens < 1 || o.maxOutputTokens > dreamGrantMaxTokens) {
		return exit.New(exit.Usage, "--max-output-tokens must be a whole number from 1 to 2,000,000")
	}

	if flags.Changed("level") && !validDreamLevel(o.level) {
		return exit.New(exit.Usage, "--level must be minimum, low, medium, high or maximum")
	}

	if o.recheck && o.level == "" {
		return exit.New(exit.Usage, "--recheck needs --level")
	}

	if o.level != "" && o.maxCalls > dreamLevelMaxCalls {
		return exit.New(exit.Usage, "--max-calls must be a whole number from 1 to 32 for a run with a level")
	}

	return nil
}

func printableASCII(value string, maximum int) bool {
	if value == "" || len(value) > maximum {
		return false
	}

	for i := range len(value) {
		if value[i] < '!' || value[i] > '~' {
			return false
		}
	}

	return true
}

// interactive reports a person at a terminal: prompts go to stderr and
// answers come from stdin.
func (c *brainCommands) interactive() bool {
	return c.env.Terminal != nil && c.env.Terminal(c.env.Stdin) && c.env.Terminal(c.env.Stderr)
}

type dreamPolicyView struct {
	Version int64    `json:"version"`
	Enabled bool     `json:"enabled"`
	Paused  bool     `json:"paused"`
	Roots   []string `json:"roots"`
	Limits  struct {
		Pages   int `json:"pages"`
		Depth   int `json:"depth"`
		Seconds int `json:"seconds"`
		Calls   int `json:"calls"`
	} `json:"limits"`
	CallOutputTokens *int64 `json:"call_output_tokens"`
}

type dreamLaunch struct {
	c       *brainCommands
	cmd     *cobra.Command
	run     *brainRun
	out     io.Writer
	options dreamGrantOptions

	session   *gateway.Session
	workspace uuid.UUID
	scopeID   uuid.UUID
	policy    dreamPolicyView
	plan      byok.BYOKPlan
	conn      byok.GrantConnection
	model     string
	calls     int
	tokens    int64

	// levelPlan is what dream-estimate plans for --level, with the queue
	// that says which entries no run can check; lowered is a cap below the
	// plan's.
	levelPlan   *dreamPlan
	queue       *dreamQueue
	notCompared []string
	lowered     bool
	passedOver  *dreamPassedOver
	// policies are the planned scopes' settings, in plan order, for a run
	// without --scope.
	policies []dreamPolicyView
	// modelOutput is the chosen model's output limit to send Brain; nil
	// when Gateway doesn't list one.
	modelOutput *int64
}

// where names what the run would check, for messages.
func (l *dreamLaunch) where() string {
	if l.options.scope != "" {
		return l.options.scope
	}

	return "the scopes you can read"
}

// scopeRows say what the run plans in each scope, in their turn: each gets
// its planned calls before any gets more, and one without calls planned is
// reached only if calls are left after every planned one.
func (l *dreamLaunch) scopeRows() [][2]string {
	rows := [][2]string{{"Scopes", "Taking turns, one call at a time, on one cap; each gets its planned calls " +
		"before any gets more."}}

	var later []string

	for _, scope := range l.levelPlan.Scopes {
		what := dreamEntries(scope.Entries)
		if scope.CompanyToCheck != nil && *scope.CompanyToCheck > 0 {
			what += " and " + dreamCompanyEntries(*scope.CompanyToCheck)
		}

		switch {
		case scope.Calls > 0:
			rows = append(rows, [2]string{"", fmt.Sprintf("  %s: %s, %s", terminalText(scope.Scope), what,
				dreamCalls(scope.Calls))})
		case scope.Entries > 0 || scope.CompanyToCheck != nil && *scope.CompanyToCheck > 0:
			rows = append(rows, [2]string{"", fmt.Sprintf("  %s: %s already compared by earlier calls; no call",
				terminalText(scope.Scope), what)})
		default:
			later = append(later, terminalText(scope.Scope))
		}
	}

	if len(later) > 0 {
		rows = append(rows, [2]string{"If calls are left", strings.Join(later, ", ")})
	}

	return rows
}

// grantScope is the scope part of the grant's operation: the scope's ID for
// one scope, workspace for several (brains#101).
func (l *dreamLaunch) grantScope() string {
	switch {
	case l.levelPlan != nil && len(l.levelPlan.Scopes) > 1:
		return "workspace"
	case l.options.scope == "" && l.levelPlan != nil:
		return l.levelPlan.Scopes[0].ScopeID
	default:
		return l.scopeID.String()
	}
}

func (l *dreamLaunch) ctx() context.Context { return l.cmd.Context() }

func (l *dreamLaunch) envName() string { return l.run.profile.Name }

func (l *dreamLaunch) start() error {
	if err := l.signIn(); err != nil {
		return err
	}

	// A run over every scope its estimate plans has no one policy to read:
	// Brain checks each scope's, and refuses one that is off or paused.
	if l.options.scope != "" {
		if err := l.readPolicy(); err != nil {
			return err
		}

		if err := l.readScopeID(); err != nil {
			return err
		}
	}

	if l.options.level != "" {
		if err := l.levelsAvailable(); err != nil {
			return err
		}
	}

	api, err := l.gateway()
	if err != nil {
		return err
	}

	conns, err := api.GrantConnections(l.ctx())
	if err != nil {
		return l.gatewayRead(err, exit.Failure, "Couldn't read your connections from hepos | Gateway. Try again.")
	}

	if err = l.readFee(api); err != nil {
		return err
	}

	if l.conn, err = l.chooseConnection(conns); err != nil {
		return err
	}

	chosen, err := l.chooseModel(api)
	if err != nil {
		return err
	}

	l.model, l.modelOutput = chosen.Slug, dreamModelOutput(chosen.MaxOutputTokens)

	if l.options.level != "" {
		err = l.planLevel()
	} else {
		err = l.chooseCap()
	}

	if err != nil {
		return err
	}

	l.summary()

	if err = l.confirm(); err != nil {
		return err
	}

	return l.grantAndRun()
}

// signIn pins the sign-in whose workspace every later call names.
func (l *dreamLaunch) signIn() error {
	minted, err := l.run.service.Mint(l.ctx(), l.run.profile, gateway.AudienceBrain, "", "")
	if err != nil {
		return l.run.movedAway(err)
	}

	if err = l.run.inExpectedWorkspace(minted.Session.Workspace); err != nil {
		return err
	}

	l.run.signIn, l.run.session, l.session = minted.Session.ID, minted.Session, minted.Session

	if l.workspace, err = uuid.Parse(minted.Session.Workspace); err != nil {
		return exit.New(exit.Auth, "choose a workspace with `hep workspaces use --env "+l.envName()+"` first")
	}

	return nil
}

func (l *dreamLaunch) readPolicy() error {
	body, err := sonic.Marshal(struct {
		Scope string `json:"scope"`
	}{l.options.scope})
	if err != nil {
		return err
	}

	res, err := l.run.jsonExchange(l.ctx(), http.MethodPost, "/v1/dream-policy", body)
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status == http.StatusForbidden {
		return errDreamNotAdministrator
	}

	if err != nil {
		return brainError(err, l.envName())
	}

	if sonic.Unmarshal(res.Body, &l.policy) != nil {
		return brainclient.ErrResponse
	}

	switch p := &l.policy; {
	case p.Version == 0 || !p.Enabled:
		return exit.New(exit.Blocked, "Dreaming is off for this scope. Turn it on and choose approved "+
			"documentation (`hep brain dream-policy --stdin`) before running.")
	case p.Paused:
		return exit.New(exit.Blocked, "Dreaming is paused for this scope. Scheduled and manual runs wait "+
			"until it is resumed.")
	case p.Limits.Calls < 1 && l.options.level == "":
		// A run with a level isn't bound by the scope's calls limit.
		return exit.New(exit.Blocked, "This scope allows no model calls. Raise its calls limit in the dream "+
			"policy to run dreaming.")
	case p.CallOutputTokens == nil || *p.CallOutputTokens < 1:
		return exit.New(exit.Blocked, "this hepos Brain can't start runs on your own connection yet")
	}

	return nil
}

// readPolicies reads what each scope the run plans reads, for the summary:
// starting the run allows it.
func (l *dreamLaunch) readPolicies() error {
	l.policies = make([]dreamPolicyView, len(l.levelPlan.Scopes))

	for i, scope := range l.levelPlan.Scopes {
		body, err := sonic.Marshal(struct {
			Scope string `json:"scope"`
		}{scope.Scope})
		if err != nil {
			return err
		}

		res, err := l.run.jsonExchange(l.ctx(), http.MethodPost, "/v1/dream-policy", body)
		if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status == http.StatusForbidden {
			return errDreamNotAdministrator
		}

		if err != nil {
			return brainError(err, l.envName())
		}

		policy := &l.policies[i]
		if sonic.Unmarshal(res.Body, policy) != nil {
			return brainclient.ErrResponse
		}

		if policy.Version == 0 || !policy.Enabled || policy.Paused {
			return exit.New(exit.Blocked, "Dreaming was turned off or paused in "+terminalText(scope.Scope)+
				" after the estimate. Nothing was started; run the command again: a new estimate leaves it out.")
		}
	}

	return nil
}

var errDreamNotAdministrator = exit.New(exit.Auth,
	"Only workspace owners and admins can start runs on their own connection.")

func (l *dreamLaunch) readScopeID() (err error) {
	l.scopeID, err = dreamScopeID(l.cmd, l.run, l.options.scope)

	return err
}

// dreamScopeID is the Brain ID of the scope at path, which run grant
// operations name.
func dreamScopeID(cmd *cobra.Command, run *brainRun, path string) (uuid.UUID, error) {
	entries, err := brainPages(cmd.Context(), run, "/v1/scopes", "scopes")
	if err != nil {
		return uuid.Nil, err
	}

	for _, entry := range entries {
		var scope brainScope
		if sonic.Unmarshal(entry, &scope) != nil {
			return uuid.Nil, brainclient.ErrResponse
		}

		if scope.Path == path {
			id, err := uuid.Parse(scope.ID)
			if err != nil {
				return uuid.Nil, brainclient.ErrResponse
			}

			return id, nil
		}
	}

	return uuid.Nil, exit.New(exit.NotFound, "Brain has no readable scope by that path")
}

// gateway is Gateway's BYOK API for the pinned sign-in's workspace.
func (l *dreamLaunch) gateway() (*byok.Client, error) {
	minted, err := l.run.service.Mint(l.ctx(), l.run.profile, gateway.AudienceBYOK, l.run.signIn, "")
	if err != nil {
		return nil, l.run.movedAway(err)
	}

	if err = l.run.inExpectedWorkspace(minted.Session.Workspace); err != nil {
		return nil, err
	}

	if minted.Session.Workspace != l.session.Workspace {
		return nil, gateway.ErrSignInChanged
	}

	client := *l.run.service.HTTP
	client.Timeout = byokCompleteTimeout

	return byok.New(l.run.profile.GatewayControl, minted.Session.Workspace, minted.Access.Token, &client)
}

// gatewayRead keeps Gateway's sign-in and permission refusals, and states
// any other failure in the launch's words.
func (l *dreamLaunch) gatewayRead(err error, code exit.Code, message string) error {
	var status *byok.HTTPError
	if errors.As(err, &status) && status.Status != http.StatusNotFound &&
		status.Status < http.StatusInternalServerError {
		return byokError(l.run.profile, err)
	}

	if l.ctx().Err() != nil {
		return l.ctx().Err()
	}

	return exit.New(code, message)
}

// readFee blocks the launch while the hepos request fee is unknown, when the
// workspace has charges of unknown amount (Gateway then refuses every call,
// even a free one), or when a fee would be charged to exhausted credits.
func (l *dreamLaunch) readFee(api *byok.Client) error {
	const unknown = "Couldn't read the hepos request fee. You can't start a run until the fee is known; " +
		"try again later."

	plan, err := api.WorkspaceBYOKPlan(l.ctx())
	if err != nil {
		return l.gatewayRead(err, exit.Blocked, unknown)
	}

	if plan.RequestFee == nil {
		return exit.New(exit.Blocked, unknown)
	}

	l.plan = plan

	credits, err := api.Credits(l.ctx())
	if err != nil {
		return l.gatewayRead(err, exit.Blocked, "Couldn't read the workspace's credits. You can't start a run "+
			"until they are known; try again later.")
	}

	switch {
	case credits.UnknownCharges > 0:
		return exit.New(exit.Blocked, "The workspace has charges hepos couldn't price, so hepos | Gateway "+
			"refuses every call until they are settled. Try again later.")
	case credits.Exhausted && plan.RequestFee.AmountMicros > 0:
		return exit.New(exit.Blocked, "Workspace credits can't cover the request fee: every call would be "+
			"refused. Add credits in hepos | Gateway, then try again.")
	}

	return nil
}

var grantProviderNames = map[string]string{
	"openrouter":  "OpenRouter",
	"huggingface": "Hugging Face",
	"openai":      "ChatGPT subscription",
	"anthropic":   "Claude subscription",
}

func grantProvider(provider string) string {
	if name, ok := grantProviderNames[provider]; ok {
		return name
	}

	return terminalText(strings.TrimPrefix(provider, "custom-"))
}

// grantProviderSent is the provider display name dream-run records: exactly
// "ChatGPT" or "Claude" for a subscription, from which readers tell who pays.
func grantProviderSent(provider string) string {
	switch provider {
	case "openai":
		return "ChatGPT"
	case "anthropic":
		return "Claude"
	default:
		return grantProvider(provider)
	}
}

func grantConnectionLabel(conn byok.GrantConnection) string {
	label := grantProvider(conn.Provider)
	if conn.KeyHint != "" {
		label += " · key " + terminalText(conn.KeyHint)
	}

	return label
}

var grantIneligibleReasons = map[string]string{
	"subscription_not_allowed": "subscriptions can't pay for work hepos runs on its servers; use an API-key " +
		"connection, such as OpenRouter",
	"reauthorization_required": "needs reconnecting in hepos | Gateway (`hep byok`)",
	"renewal_pending":          "being checked by its provider; try again in a few minutes",
	"retired":                  "retired; connect again in hepos | Gateway",
	"provider_disabled":        "this provider is turned off in hepos | Gateway",
	"provider_not_allowed":     "this workspace doesn't allow this provider",
}

func grantIneligible(reason string) string {
	if text, ok := grantIneligibleReasons[reason]; ok {
		return text
	}

	return "Not available"
}

func (l *dreamLaunch) chooseConnection(conns []byok.GrantConnection) (byok.GrantConnection, error) {
	if len(conns) == 0 {
		return byok.GrantConnection{}, exit.New(exit.Blocked, "You haven't connected a provider account. "+
			"Connect an OpenRouter, Hugging Face or custom provider key with `hep byok`, then try again.")
	}

	if l.options.connection != "" {
		for _, conn := range conns {
			if !strings.EqualFold(conn.ID, l.options.connection) {
				continue
			}

			if !conn.Eligible {
				return conn, exit.New(exit.Blocked, "That connection can't pay for a Brain run: "+
					grantIneligible(conn.IneligibleReason)+".")
			}

			return conn, nil
		}

		return byok.GrantConnection{}, exit.New(exit.NotFound,
			"--connection is not one of your personal connections in hepos | Gateway; run without it to choose")
	}

	eligible := make([]byok.GrantConnection, 0, len(conns))

	fmt.Fprintln(l.out, "Your connections:")

	for _, conn := range conns {
		if conn.Eligible {
			eligible = append(eligible, conn)
			fmt.Fprintf(l.out, "  %d. %s\n", len(eligible), grantConnectionLabel(conn))

			continue
		}

		fmt.Fprintf(l.out, "  -  %s (can't be chosen: %s)\n", grantConnectionLabel(conn),
			grantIneligible(conn.IneligibleReason))
	}

	switch len(eligible) {
	case 0:
		return byok.GrantConnection{}, exit.New(exit.Blocked, "None of your connections can pay for a Brain "+
			"run. Manage them in hepos | Gateway (`hep byok`), then try again.")
	case 1:
		fmt.Fprintf(l.out, "Using %s, your only connection that can pay for this run.\n",
			grantConnectionLabel(eligible[0]))

		return eligible[0], nil
	}

	for {
		answer, err := l.ask(fmt.Sprintf("Choose a connection (1-%d), or q to cancel: ", len(eligible)))
		if err != nil {
			return byok.GrantConnection{}, err
		}

		if n, convErr := strconv.Atoi(answer); convErr == nil && n >= 1 && n <= len(eligible) {
			return eligible[n-1], nil
		}

		fmt.Fprintf(l.out, "Enter a number from 1 to %d.\n", len(eligible))
	}
}

// ask reads one trimmed answer; q, or the end of input, cancels the launch.
func (l *dreamLaunch) ask(prompt string) (string, error) {
	fmt.Fprint(l.out, prompt)

	line, err := l.c.env.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}

	answer := strings.TrimSpace(line)
	if answer == "q" || (errors.Is(err, io.EOF) && answer == "") {
		return "", errDreamCancelled
	}

	return answer, nil
}

func (l *dreamLaunch) chooseModel(api *byok.Client) (byok.Model, error) {
	label := grantConnectionLabel(l.conn)

	listed, err := api.ConnectionModels(l.ctx(), l.conn.ID)
	if err != nil {
		return byok.Model{}, l.gatewayRead(err, exit.Failure, "Couldn't read models for "+label+". Try again.")
	}

	// Only models Gateway marks run_grant_available can serve a run grant.
	models := make([]byok.Model, 0, len(listed))
	for _, model := range listed {
		if model.RunGrantAvailable {
			models = append(models, model)
		}
	}

	if l.options.model != "" {
		for _, model := range listed {
			if model.Slug != l.options.model {
				continue
			}

			if !model.RunGrantAvailable {
				return byok.Model{}, exit.New(
					exit.Blocked,
					"the --model you gave isn't available for Brain runs on this "+
						"connection; run without --model to choose one",
				)
			}

			return model, nil
		}

		return byok.Model{}, exit.New(exit.NotFound, "the connection doesn't list the --model you gave; run without "+
			"--model to choose one")
	}

	if len(models) == 0 {
		return byok.Model{}, exit.New(
			exit.Blocked,
			label+" lists no models Brain runs can use. Check the connection and "+
				"the workspace's models in hepos | Gateway.",
		)
	}

	if len(models) == 1 {
		fmt.Fprintf(l.out, "Using %s, the only model on %s that Brain runs can use.\n",
			terminalText(models[0].Slug), label)

		return models[0], nil
	}

	matches := models

	for {
		shown := matches[:min(len(matches), dreamModelsShown)]

		fmt.Fprintf(l.out, "Models on %s:\n", label)

		for i, model := range shown {
			fmt.Fprintf(l.out, "  %d. %s", i+1, terminalText(model.Slug))

			if model.DisplayName != "" && model.DisplayName != model.Slug {
				fmt.Fprintf(l.out, " (%s)", terminalText(model.DisplayName))
			}

			fmt.Fprintln(l.out)
		}

		if more := len(matches) - len(shown); more > 0 {
			fmt.Fprintf(l.out, "  … and %d more; type part of a name to narrow the list.\n", more)
		}

		answer, err := l.ask(fmt.Sprintf("Choose a model (1-%d), type part of a name to filter, or q to "+
			"cancel: ", len(shown)))
		if err != nil {
			return byok.Model{}, err
		}

		if n, convErr := strconv.Atoi(answer); convErr == nil && n >= 1 && n <= len(shown) {
			return shown[n-1], nil
		}

		matches = filterModels(models, answer)
		if len(matches) == 0 {
			fmt.Fprintln(l.out, "No models match; showing all of them.")

			matches = models
		}
	}
}

func filterModels(models []byok.Model, text string) []byok.Model {
	text = strings.ToLower(text)
	if text == "" {
		return models
	}

	out := make([]byok.Model, 0, len(models))

	for _, model := range models {
		if strings.Contains(strings.ToLower(model.Slug), text) ||
			strings.Contains(strings.ToLower(model.DisplayName), text) {
			out = append(out, model)
		}
	}

	return out
}

func (l *dreamLaunch) chooseCap() error {
	callLimit := min(l.policy.Limits.Calls, dreamGrantMaxCalls)
	perCall := *l.policy.CallOutputTokens

	l.calls = l.options.maxCalls
	if l.calls == 0 {
		calls, err := l.askNumber(fmt.Sprintf("Model calls for this run (1 to %d; this scope's limit) [%d]: ",
			callLimit, callLimit), int64(callLimit), int64(callLimit))
		if err != nil {
			return err
		}

		l.calls = int(calls)
	} else if l.calls > callLimit {
		return exit.New(exit.Usage, fmt.Sprintf("--max-calls must be a whole number from 1 to %d, this scope's "+
			"limit", callLimit))
	}

	tokenLimit := min(int64(l.calls)*perCall, dreamGrantMaxTokens)

	l.tokens = l.options.maxOutputTokens
	if l.tokens > tokenLimit {
		return exit.New(exit.Usage, "--max-output-tokens must be a whole number from 1 to "+grouped(tokenLimit)+
			" for this many calls")
	}

	if !l.conn.OutputLimitEnforced {
		// The sentence's "this" is the token total, so it follows the number.
		if l.tokens == 0 {
			fmt.Fprintf(l.out, "Output tokens: Brain starts no new call after the total you choose, from 1 to %s.\n",
				grouped(tokenLimit))
		} else {
			fmt.Fprintln(l.out, l.tokenStop())
		}

		fmt.Fprintln(l.out, l.noOutputLimit())
	}

	if l.tokens == 0 {
		prompt := fmt.Sprintf("Output tokens in total (1 to %s; up to %s per call) [%s]: ",
			grouped(tokenLimit), grouped(perCall), grouped(tokenLimit))
		if !l.conn.OutputLimitEnforced {
			prompt = fmt.Sprintf("Output tokens after which Brain starts no new call (1 to %s) [%s]: ",
				grouped(tokenLimit), grouped(tokenLimit))
		}

		tokens, err := l.askNumber(prompt, tokenLimit, tokenLimit)
		if err != nil {
			return err
		}

		l.tokens = tokens
	}

	return nil
}

// planLevel reads what the run would check at --level on the chosen model,
// and takes the plan's cap; the flags can only lower it.
func (l *dreamLaunch) planLevel() error {
	fmt.Fprintln(l.out, "Reading what this run would check…")

	_, estimate, err := readDreamEstimate(l.cmd, l.run, dreamEstimateRequest{
		Scope: l.options.scope, Recheck: l.options.recheck, Model: l.model, ModelMaxOutputTokens: l.modelOutput,
	}, true)
	if errors.Is(err, errDreamNothingQueued) {
		return exit.New(exit.OK, "Nothing waits to be checked in "+l.where()+". Nothing was started.")
	}

	if err != nil {
		return err
	}

	if _, l.queue, err = readDreamQueue(l.cmd, l.run); err != nil {
		return err
	}

	plan := estimate.Levels[l.options.level]

	// A Brain from before runs over several scopes (brains#101) sends no
	// passed_over and refuses more than one scope after the grant exists.
	if len(plan.Scopes) > 1 && estimate.PassedOver == nil {
		return exit.New(exit.Blocked, "This hepos Brain runs one scope at a time. Add --scope with one of them. "+
			"Nothing was started.")
	}

	l.passedOver = estimate.PassedOver
	// A plan of only company entries, or a careful one of 0 entries with
	// calls, still runs: only no entries, no company entries and no calls is
	// nothing to do.
	if plan.Entries == 0 && plan.companyToCheck() == 0 && plan.Calls == 0 || plan.MaxCalls < 1 ||
		len(plan.Scopes) == 0 {
		return l.nothingToPlan(plan)
	}

	lines, known := dreamNotCompared(plan, l.queue, l.model)
	if !known {
		return exit.New(exit.Failure, "hepos Brain's queue doesn't list the scope this run would check, so hep "+
			"can't say what it leaves out. Nothing was started; try again later.")
	}

	if estimate.CompanyWithheld != nil {
		lines = append([]string{estimate.CompanyWithheld.text()}, lines...)
	}

	l.levelPlan, l.notCompared = plan, lines
	calls := min(plan.MaxCalls, dreamLevelMaxCalls)
	tokens := min(plan.MaxOutputTokens, dreamGrantMaxTokens)
	// A call starts only when a full answer fits in what's left: the plan's
	// tokens per call, and never less than the scope's when there is one.
	perCall := plan.MaxOutputTokens / plan.MaxCalls
	if l.policy.CallOutputTokens != nil {
		perCall = max(perCall, *l.policy.CallOutputTokens)
	}

	if l.options.scope == "" {
		if err := l.readPolicies(); err != nil {
			return err
		}

		for i := range l.policies {
			if tokens := l.policies[i].CallOutputTokens; tokens != nil {
				perCall = max(perCall, *tokens)
			}
		}
	}

	switch {
	case int64(l.options.maxCalls) > calls:
		return exit.New(exit.Usage, fmt.Sprintf("--max-calls can only lower the cap: this level plans up to %d "+
			"calls", calls))
	case l.options.maxOutputTokens > tokens:
		return exit.New(exit.Usage, "--max-output-tokens can only lower the cap: this level plans up to "+
			grouped(tokens)+" output tokens")
	case l.options.maxOutputTokens > 0 && l.options.maxOutputTokens < perCall:
		// Brain makes no call unless a full answer fits in what's left.
		return exit.New(exit.Usage, "--max-output-tokens must leave room for one full answer: at least "+
			grouped(perCall)+" output tokens in this scope")
	}

	l.calls, l.tokens = int(calls), tokens

	if l.options.maxCalls > 0 {
		l.calls = l.options.maxCalls
	}

	if l.options.maxOutputTokens > 0 {
		l.tokens = l.options.maxOutputTokens
	}

	l.lowered = int64(l.calls) < calls || l.tokens < tokens

	return nil
}

// nothingToPlan says why a level plans no entries: entries too long for the
// chosen model are the usual reason, and another model may check them.
func (l *dreamLaunch) nothingToPlan(plan *dreamPlan) error {
	tooLong := 0

	var tooSmall []string

	for _, left := range plan.LeftByScope {
		tooLong += len(left.SetAside)

		if left.ModelTooSmall != nil {
			tooSmall = append(tooSmall, terminalText(left.Scope)+" ("+left.ModelTooSmall.text(l.model)+")")
		}
	}

	estimate := "hep brain dream-estimate --model MODEL"
	if l.options.scope != "" {
		estimate = "hep brain dream-estimate --scope " + l.options.scope + " --model MODEL"
	}

	switch {
	case len(tooSmall) > 0:
		return exit.New(exit.Blocked, fmt.Sprintf("At %s, no run on %s takes what waits: %s. Choose another "+
			"model, or see `%s`. Nothing was started.", l.options.level, terminalText(l.model),
			strings.Join(tooSmall, "; "), estimate))
	case tooLong > 0:
		return exit.New(exit.Blocked, fmt.Sprintf(
			"At %s, this run has nothing it can check on %s: %s %s too "+
				"long for that model. Choose another model, or see `%s`. Nothing was started.",
			l.options.level,
			terminalText(
				l.model,
			),
			dreamEntries(int64(tooLong)),
			map[bool]string{true: "is", false: "are"}[tooLong == 1],
			estimate,
		))
	}

	return exit.New(exit.OK, "At "+l.options.level+", this run has nothing to check. Nothing was started.")
}

// levelsAvailable asks Brain for one run of several calls: a Brain without
// them answers 404, before the person chooses anything.
func (l *dreamLaunch) levelsAvailable() error {
	_, err := l.run.jsonExchange(l.ctx(), http.MethodPost, "/v1/dream-series", []byte(`{"limit":1}`))
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status == http.StatusNotFound {
		return exit.New(exit.Blocked, "This hepos Brain can't run a level yet. Run without --level, or try "+
			"again once it can. Nothing was started.")
	}

	if err != nil {
		return dreamReadError(err, l.run)
	}

	return nil
}

func (l *dreamLaunch) askNumber(prompt string, maximum, preset int64) (int64, error) {
	for {
		answer, err := l.ask(prompt)
		if err != nil {
			return 0, err
		}

		if answer == "" {
			return preset, nil
		}

		n, convErr := strconv.ParseInt(strings.ReplaceAll(answer, ",", ""), 10, 64)
		if convErr == nil && n >= 1 && n <= maximum {
			return n, nil
		}

		fmt.Fprintf(l.out, "Enter a whole number from 1 to %s.\n", grouped(maximum))
	}
}

// grouped writes n with thousands separators, as people read counts.
func grouped(n int64) string {
	digits := strconv.FormatInt(n, 10)
	if n < 0 || len(digits) <= 3 {
		return digits
	}

	var b strings.Builder

	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}

		b.WriteRune(d)
	}

	return b.String()
}

// usd writes exact microdollars as dollars, with at least two decimals and
// no rounding: a fee of 2,000 micros is $0.002.
func usd(micros int64) string {
	return "$" + grouped(micros/1_000_000) + "." + usdFraction(micros)
}

// usdFraction is the part of microdollars after the point: 2 to 6 decimals.
func usdFraction(micros int64) string {
	fraction := fmt.Sprintf("%06d", micros%1_000_000)
	fraction = strings.TrimRight(fraction, "0")

	for len(fraction) < 2 {
		fraction += "0"
	}

	return fraction
}

func (l *dreamLaunch) summary() {
	provider := grantProvider(l.conn.Provider)
	fee := l.plan.RequestFee.AmountMicros
	credits := "workspace credits"

	if name := strings.TrimSpace(l.session.WorkspaceName); name != "" {
		credits = gateway.Clean(name, maxWorkspaceText) + " credits"
	}

	sources := "approved documentation sources"
	if len(l.policy.Roots) == 1 {
		sources = "approved documentation source"
	}

	rows := [][2]string{{"Scope", l.options.scope}}
	if l.options.scope == "" && l.levelPlan != nil {
		rows = l.scopeRows()
	}

	if plan := l.levelPlan; plan != nil {
		checks := plan.planned()
		if l.options.recheck {
			checks = "checks again what was checked longest ago: " + checks
		}

		planned := fmt.Sprintf("%s calls, up to %s with the calls kept for a batch that must be split; about %s "+
			"input tokens (an estimate)", grouped(plan.Calls), grouped(plan.MaxCalls), grouped(plan.InputTokens))
		if plan.Calls == 0 {
			planned = "No model call: earlier calls already compared these entries, so the run only records " +
				"that everything was compared."
		}

		rows = append(rows,
			[2]string{"Level", l.options.level + ", one call at a time: " + checks},
			[2]string{"Plan", planned},
		)

		for _, line := range plan.modelLimits(l.model, int64(l.calls)) {
			rows = append(rows, [2]string{"Small calls", line})
		}

		for _, passed := range l.passedOver.lines() {
			rows = append(rows, [2]string{"Left out", passed})
		}

		if l.lowered {
			rows = append(rows, [2]string{"Your cap", "Lower than the plan's, so the run may stop before it " +
				"has checked everything planned; the rest waits for a later run."})
		}

		for i, line := range l.notCompared {
			label := ""
			if i == 0 {
				label = "Not compared"
			}

			rows = append(rows, [2]string{label, line})
		}

		// Consent: company text may go to the model even where the plan
		// sends none.
		if text := plan.companyText(); text != "" {
			rows = append(rows, [2]string{"Company text", text})
		}
	}

	if l.options.scope == "" {
		rows = append(rows, [2]string{"Reads", "Changed guidance in these scopes, and the approved documentation " +
			"each one's settings name:"})

		for i, scope := range l.levelPlan.Scopes {
			policy := &l.policies[i]
			rows = append(rows, [2]string{"", fmt.Sprintf("  %s: up to %d pages, link depth %d, %d seconds",
				terminalText(scope.Scope), policy.Limits.Pages, policy.Limits.Depth, policy.Limits.Seconds)})

			for _, root := range policy.Roots {
				rows = append(rows, [2]string{"", "    " + terminalText(root)})
			}
		}
	} else {
		rows = append(rows,
			[2]string{"Reads", fmt.Sprintf("Changed guidance in this scope and %d %s.", len(l.policy.Roots),
				sources)})

		for _, root := range l.policy.Roots {
			rows = append(rows, [2]string{"", "  " + terminalText(root)})
		}

		rows = append(rows, [2]string{"", fmt.Sprintf("Up to %d pages, link depth %d, %d seconds.",
			l.policy.Limits.Pages, l.policy.Limits.Depth, l.policy.Limits.Seconds)})
	}

	rows = append(rows,
		[2]string{"Connection", grantConnectionLabel(l.conn) + " (yours)"},
		[2]string{"Model", terminalText(l.model)},
	)

	if l.conn.OutputLimitEnforced {
		rows = append(rows, [2]string{"Cap", fmt.Sprintf("Up to %s model calls and %s output tokens",
			grouped(int64(l.calls)), grouped(l.tokens))})
	} else {
		rows = append(rows,
			[2]string{"Cap", fmt.Sprintf("Up to %s model calls", grouped(int64(l.calls)))},
			[2]string{"Output tokens", l.tokenStop()},
			[2]string{"", l.noOutputLimit()},
		)
	}

	if grantSubscription(l.conn.Provider) {
		rows = append(rows, [2]string{"Your plan", "Uses your " + provider + "'s allowance, not provider " +
			"credits. hepos can't see that usage."})
	} else {
		rows = append(rows, [2]string{"Your provider bill", "Billed to your " + provider + " account. hepos " +
			"can't see that cost."})
	}

	if fee == 0 {
		rows = append(rows, [2]string{"hepos request fee", "None. " + terminalText(l.plan.PlanName) +
			" charges $0 per call."})
	} else {
		rows = append(rows, [2]string{"hepos request fee", fmt.Sprintf("%s per call, charged to %s. Up to %s "+
			"for this run.", usd(fee), credits, usd(fee*int64(l.calls)))})
	}

	result := "Suggestions only, for an owner to review. Nothing in shared memory changes, no votes are cast " +
		"and the run doesn't repeat."
	if l.levelPlan != nil {
		result += " Each call publishes on its own, so what was checked stays checked however the run ends."
	}

	rows = append(rows,
		[2]string{"Result", result},
		[2]string{"Permission", "Ends when the run finishes or you stop it, and at the latest 24 hours after " +
			"you start. If the run hasn't used it within 30 minutes, it lapses unused."},
	)

	fmt.Fprintln(l.out, "\nReview your run")

	for _, row := range rows {
		fmt.Fprintf(l.out, "  %-19s %s\n", row[0], row[1])
	}

	fmt.Fprintln(l.out, "\nStarting gives hepos Brain permission to make these calls on your connection. "+
		"You'll be asked again for every run.")
}

// grantSubscription reports a provider plan (a ChatGPT plan or a Claude
// subscription): the run uses its allowance, not provider credits.
func grantSubscription(provider string) bool { return provider == "openai" || provider == "anthropic" }

// noOutputLimit says that the provider may not receive each call's output
// limit, so the token cap stops further calls but doesn't bound one.
func (l *dreamLaunch) noOutputLimit() string {
	provider := "ChatGPT doesn't"
	if l.conn.Provider != "openai" {
		provider = grantProvider(l.conn.Provider) + " may not"
	}

	return provider + " accept an output limit, so one call can use more than this. Brain won't start another " +
		"call after it."
}

// tokenStop states what the token cap does when the provider may not limit
// a single call.
func (l *dreamLaunch) tokenStop() string {
	return "Brain starts no new call after " + grouped(l.tokens) + " output tokens."
}

func (l *dreamLaunch) confirm() error {
	if !l.conn.OutputLimitEnforced {
		fmt.Fprintln(l.out, l.tokenStop())
		fmt.Fprintln(l.out, l.noOutputLimit())
	}

	answer, err := l.ask(`Type "start" to allow and start this run; anything else cancels: `)
	if err != nil {
		return err
	}

	if answer != "start" {
		return errDreamCancelled
	}

	return nil
}

// person is Accounts' person API with the pinned sign-in's own account API
// token for the workspace: Accounts' run grant routes accept only its own
// audience (hepaccount-api), never a product's.
func (l *dreamLaunch) person() (*accountapi.Person, string, error) {
	return dreamPerson(l.ctx(), l.run, l.session.Workspace)
}

func dreamPerson(ctx context.Context, run *brainRun, workspace string) (*accountapi.Person, string, error) {
	minted, err := run.service.Mint(ctx, run.profile, gateway.AudienceAccounts, run.signIn, "")
	if err != nil {
		return nil, "", run.movedAway(err)
	}

	// A grant is created or revoked only in the workspace --workspace names.
	if err = run.inExpectedWorkspace(minted.Session.Workspace); err != nil {
		return nil, "", err
	}

	if minted.Session.Workspace != workspace {
		return nil, "", gateway.ErrSignInChanged
	}

	client := *run.service.HTTP
	client.Timeout = dreamAccountsWait

	person, err := accountapi.NewPerson(accountapi.PersonConfig{BaseURL: run.profile.AccountsAPI, HTTPClient: &client})

	return person, minted.Access.Token, err
}

func (l *dreamLaunch) grantAndRun() error {
	operationID, err := uuid.NewV7()
	if err != nil {
		return err
	}

	operation := "brain.dream:" + l.grantScope() + ":" + operationID.String()

	// Mint the Brain token now: a sign-in failure after the grant exists would
	// leave it unused and could not tell whether dream-run was sent.
	if _, err = l.run.service.Mint(l.ctx(), l.run.profile, gateway.AudienceBrain, l.run.signIn, ""); err != nil {
		return l.run.movedAway(err)
	}

	person, token, err := l.person()
	if err != nil {
		return err
	}

	fmt.Fprintln(l.out, "Allowing…")

	grant, err := person.CreateRunGrant(l.ctx(), token, l.workspace, accountapi.NewRunGrant{
		Product: dreamGrantProduct, ActingClient: dreamGrantActing, Operation: operation,
		ConnectionID: uuid.MustParse(l.conn.ID), Model: l.model, MaxCalls: int32(l.calls), //nolint:gosec // ≤ 200.
		MaxOutputTokens: l.tokens, ExpiresIn: int64(dreamGrantFirstUse / time.Second),
	})
	if err == nil && grant.ID == uuid.Nil {
		err = accountapi.ErrNoAnswer
	}

	if errors.Is(err, accountapi.ErrNoAnswer) {
		return l.unknownGrant(person, token, operation)
	}

	if err != nil {
		return l.grantRefused(err)
	}

	fmt.Fprintln(l.out, "Starting run…")

	return l.startRun(person, token, grant, operationID, operation)
}

func (l *dreamLaunch) grantRefused(err error) error {
	refusal, ok := errors.AsType[*accountapi.Error](err)
	if !ok {
		return err
	}

	login := "`hep login --env " + l.envName() + " --replace`"

	switch refusal.Status {
	case http.StatusPreconditionRequired:
		return exit.New(exit.Auth, "Allowing spending on your connection needs a sign-in from the last 15 "+
			"minutes. Sign in again with "+login+", then run this command again. Nothing was started.")
	case http.StatusUnauthorized:
		return exit.New(exit.Auth, "hepos Accounts didn't accept your sign-in. Sign in again with "+login+
			", then run this command again. Nothing was started.")
	case http.StatusForbidden:
		return exit.New(exit.Auth, "hepos Accounts didn't allow this: your membership or session changed. "+
			"Sign in to the right workspace and try again. Nothing was started.")
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "hepos Accounts doesn't list you as a member of this workspace. "+
			"Nothing was started.")
	case http.StatusConflict:
		return exit.New(exit.Blocked, "This workspace is archived. Nothing was started.")
	case http.StatusTooManyRequests:
		return exit.New(exit.Failure, "hepos Accounts is limiting requests from this sign-in; wait a minute "+
			"and try again. Nothing was started.")
	case http.StatusBadRequest:
		return exit.New(exit.Usage, "hepos Accounts refused this run's model or cap. Nothing was started.")
	default:
		return exit.New(exit.Failure, "hepos Accounts refused the permission. Nothing was started.")
	}
}

// lookUp reads the person's grant for this run's operation, if any. It never
// creates one.
func (l *dreamLaunch) lookUp(person *accountapi.Person, token, operation string) (*accountapi.RunGrant, error) {
	grants, err := person.ListRunGrants(l.ctx(), token, l.workspace, accountapi.RunGrantFilter{Operation: operation})
	if err != nil {
		return nil, err
	}

	for i := range grants {
		if grants[i].Operation == operation {
			return &grants[i], nil
		}
	}

	return nil, nil //nolint:nilnil // No grant is an answer, not an error.
}

// unknownGrant reports what Accounts holds after a creation whose outcome is
// unknown. hep never sends the creation again.
func (l *dreamLaunch) unknownGrant(person *accountapi.Person, token, operation string) error {
	fmt.Fprintln(l.out, "hepos Accounts didn't answer. Checking whether your permission was saved…")

	grant, err := l.lookUp(person, token, operation)

	switch {
	case err != nil:
		return exit.New(exit.Failure, "hepos Accounts didn't answer, and hep couldn't check whether your "+
			"permission for this run was saved. Nothing was started; a saved permission lapses unused within "+
			"30 minutes. Run the command again later.")
	case grant == nil:
		return exit.New(exit.Failure, "hepos Accounts didn't answer and saved no permission for this run. "+
			"Nothing was started or charged; run the command again.")
	default:
		return exit.New(exit.Failure, fmt.Sprintf("hepos Accounts didn't answer in time, but saved your "+
			"permission for this run (grant %s, %s). Nothing was started and hep doesn't send it again: it "+
			"lapses unused at %s. Run the command again for a new run.", grant.ID, terminalText(grant.State),
			grant.FirstExchangeBy.Local().Format(time.Kitchen)))
	}
}

func (l *dreamLaunch) startRun(
	person *accountapi.Person, token string, grant accountapi.RunGrant, operationID uuid.UUID, operation string,
) error {
	label := grantConnectionLabel(l.conn)
	if utf8.RuneCountInString(label) > dreamGrantMaxLabel {
		label = string([]rune(label)[:dreamGrantMaxLabel])
	}

	request := dreamStartRequest{
		Scope: l.options.scope, OperationID: operationID.String(), Grant: grant.ID.String(),
		Provider: grantProviderSent(l.conn.Provider), ConnectionLabel: label, ModelMaxOutputTokens: l.modelOutput,
	}

	if plan := l.levelPlan; plan != nil {
		// A run with a level names the scopes the estimate planned instead
		// of scope.
		request.Scope, request.Level, request.Recheck = "", l.options.level, l.options.recheck

		for _, scope := range plan.Scopes {
			request.Scopes = append(request.Scopes, scope.ScopeID)
		}
	}

	body, err := sonic.Marshal(request)
	if err != nil {
		return err
	}

	endpoint, _ := brainclient.ParseEndpoint(http.MethodPost, "/v1/dream-run")

	// sent is whether Brain may have the request. One refused for its token
	// was not accepted, and hep can still fail before it sends another.
	sent := false

	res, err := brainBearerRequest(l.ctx(), l.run, func(token string) (brainclient.JSONResult, error) {
		res, err := l.run.client.JSON(l.ctx(), token, endpoint, body)
		problem, refused := errors.AsType[*brainclient.Problem](err)
		sent = !refused || problem.Status != http.StatusUnauthorized

		return res, err
	})

	var answer struct {
		Queued   *bool  `json:"queued"`
		SeriesID string `json:"series_id"`
	}

	problem, refused := errors.AsType[*brainclient.Problem](err)

	switch {
	case err == nil && sonic.Unmarshal(res.Body, &answer) == nil && answer.Queued != nil &&
		(l.levelPlan == nil || brainclient.ValidID(answer.SeriesID)):
		// queued false is a replayed operation: the run is queued all the same,
		// and its grant must stay.
	case refused && problem.Code != "" && problem.Status < http.StatusInternalServerError:
		return l.withdraw(person, token, grant, l.refusal(problem))
	case err != nil && !sent:
		return l.withdraw(person, token, grant,
			exit.New(exit.CodeOf(err), "The run was not started: "+brainError(err, l.envName()).Error()+"."))
	case refused && problem.Code == "pilot_stopped":
		// Brain refuses before queueing anything, so it certainly hasn't
		// started the run: the grant is withdrawn at once. Any other 5xx may
		// follow a commit, so it is an unknown outcome.
		return l.withdraw(person, token, grant, l.refusal(problem))
	default:
		return l.unknownRun(person, token, operationID, operation)
	}

	if jsonOutput(l.cmd) {
		var scopes []string

		if l.levelPlan != nil {
			for _, scope := range l.levelPlan.Scopes {
				scopes = append(scopes, scope.Scope)
			}
		}

		return printJSON(l.cmd, struct {
			Queued          bool      `json:"queued"`
			OperationID     string    `json:"operation_id"`
			SeriesID        string    `json:"series_id,omitempty"`
			Scope           string    `json:"scope,omitempty"`
			Scopes          []string  `json:"scopes,omitempty"`
			Level           string    `json:"level,omitempty"`
			GrantID         string    `json:"grant_id"`
			FirstExchangeBy time.Time `json:"first_exchange_by"`
			ExpiresAt       time.Time `json:"expires_at"`
		}{
			true, operationID.String(), answer.SeriesID, l.options.scope, scopes, l.options.level,
			grant.ID.String(), grant.FirstExchangeBy, grant.ExpiresAt,
		})
	}

	started := fmt.Sprintf("Operation: %s (dream-history shows it as operation_id)", operationID)
	if answer.SeriesID != "" {
		started = fmt.Sprintf("Run: %s\nOperation: %s", answer.SeriesID, operationID)
	}

	_, err = fmt.Fprintf(
		l.cmd.OutOrStdout(),
		"Run started on your %s connection. You can close this terminal; "+
			"the run continues.\n%s\n%s\n",
		grantProvider(l.conn.Provider),
		started,
		commandHints(l.cmd, l.followUp(operationID, answer.SeriesID)),
	)

	return err
}

// dreamStartRequest is dream-run's body for a run on the caller's own
// connection: scope alone, or a level and the scopes the estimate planned.
type dreamStartRequest struct {
	Scope           string   `json:"scope,omitempty"`
	Level           string   `json:"level,omitempty"`
	Scopes          []string `json:"scopes,omitempty"`
	Recheck         bool     `json:"recheck,omitempty"`
	OperationID     string   `json:"operation_id"`
	Grant           string   `json:"grant"`
	Provider        string   `json:"provider"`
	ConnectionLabel string   `json:"connection_label"`
	// ModelMaxOutputTokens is the model's own output limit, as Gateway
	// lists it: Brain asks no call for more.
	ModelMaxOutputTokens *int64 `json:"model_max_output_tokens,omitempty"`
}

// dreamModelOutput is the model output limit Gateway lists, as Brain takes
// it (256 to 1,000,000): above that is no limit Brain reaches, and below
// it, or unknown, is not sent.
func dreamModelOutput(limit *int64) *int64 {
	if limit == nil || *limit < 256 {
		return nil
	}

	return new(min(*limit, 1_000_000))
}

// followUp names the commands that follow and stop the run, in this
// command's environment.
func (l *dreamLaunch) followUp(operationID uuid.UUID, seriesID string) string {
	follow := "hep brain dream-history --scope " + l.options.scope + " --env " + l.envName()

	switch {
	case seriesID != "":
		follow = "hep brain dream-series " + seriesID + " --env " + l.envName()
	case l.levelPlan != nil:
		follow = "hep brain dream-series --operation " + operationID.String() + " --env " + l.envName()
	}

	stop := fmt.Sprintf("hep brain dream-stop %s --scope %s --env %s", operationID, l.options.scope, l.envName())
	if l.options.scope == "" {
		// Without --scope, dream-stop finds the run by its operation ID.
		stop = fmt.Sprintf("hep brain dream-stop %s --env %s", operationID, l.envName())
	}

	return fmt.Sprintf("Follow it with `%s`; stop it with `%s`.", follow, stop)
}

// refusal states Brain's refusal of the start. Without --scope hep can't
// name the scope that changed after the estimate, since it keeps no server
// text; a new estimate leaves that scope out.
func (l *dreamLaunch) refusal(problem *brainclient.Problem) error {
	if l.options.scope != "" {
		return dreamRunRefusal(problem)
	}

	again := " Run the command again: a new estimate leaves that scope out."

	switch {
	case problem.Code == "policy_off" || problem.Code == "policy_paused":
		return exit.New(exit.Blocked, "Dreaming was turned off or paused in a scope this run covers, after you "+
			"chose."+again)
	case problem.Code == "dream_conflict":
		return exit.New(exit.Conflict, "A run started meanwhile in a scope this run covers; only one runs at a "+
			"time in each."+again)
	case problem.Status == http.StatusNotFound:
		return exit.New(exit.NotFound, "You can no longer read a scope this run covers."+again)
	default:
		return dreamRunRefusal(problem)
	}
}

func dreamRunRefusal(problem *brainclient.Problem) error {
	switch {
	case problem.Code == "policy_off":
		return exit.New(exit.Blocked, "Dreaming is off for this scope: it changed after you chose.")
	case problem.Code == "policy_paused":
		return exit.New(exit.Blocked, "Dreaming is paused for this scope: it changed after you chose.")
	case problem.Code == "cap_over_limit":
		return exit.New(exit.Usage, "This scope now allows fewer model calls or output tokens. Lower the cap.")
	case problem.Code == "not_administrator" || problem.Status == http.StatusForbidden:
		return errDreamNotAdministrator
	case problem.Code == "grant_closed":
		return exit.New(exit.Failure, "Your permission closed before the run could start.")
	case problem.Code == "grant_mismatch":
		return exit.New(exit.Failure, "hepos Brain didn't accept the permission for this run.")
	case problem.Code == "pilot_stopped":
		return exit.New(exit.Blocked, "hepos Brain is stopped. Runs can't start until it is restarted.")
	case problem.Code == "nothing_queued":
		return exit.New(exit.OK, "Nothing waits to be checked any more: it changed after you chose.")
	case problem.Code == "entries_waiting":
		return exit.New(exit.Blocked, "Entries now wait to be checked, so a recheck can't start: it changed "+
			"after you chose. Run without --recheck.")
	case problem.Code == "one_scope":
		return exit.New(exit.Failure, "hepos Brain runs one scope at a time with a level.")
	case problem.Code == "model_too_small":
		return exit.New(exit.Blocked, "Every scope that waits is too large for this model: it answers so few "+
			"entries at once that each would take more than three full runs. Choose another model.")
	case problem.Status == http.StatusConflict:
		return exit.New(exit.Conflict, "A run is already in progress for this scope; only one runs at a time.")
	case problem.Status == http.StatusNotFound:
		return exit.New(exit.NotFound, "Brain has no readable scope by that path.")
	case problem.Status == http.StatusServiceUnavailable:
		return exit.New(exit.Failure, "hepos Brain is unavailable. Try again later.")
	default:
		return exit.New(exit.Failure, "hepos Brain refused the run.")
	}
}

// withdraw revokes the grant of a run Brain refused with a reason (a 4xx
// with a code), and says so with the refusal.
func (l *dreamLaunch) withdraw(
	person *accountapi.Person, token string, grant accountapi.RunGrant, refusal error,
) error {
	suffix := " Your permission was withdrawn; nothing was charged."
	if _, err := person.RevokeRunGrant(l.ctx(), token, l.workspace, grant.ID); err != nil {
		suffix = fmt.Sprintf(" Your permission couldn't be withdrawn automatically; it lapses unused at %s.",
			grant.FirstExchangeBy.Local().Format(time.Kitchen))
	}

	return exit.New(exit.CodeOf(refusal), refusal.Error()+suffix)
}

// unknownRun reports the run's grant after a start whose outcome is unknown.
// hep never sends the start again.
func (l *dreamLaunch) unknownRun(
	person *accountapi.Person, token string, operationID uuid.UUID, operation string,
) error {
	check := "Check the run before trying again. " + l.followUp(operationID, "")
	unknown := "We don't know whether the run started: hepos Brain gave no clear answer, and hep doesn't send " +
		"the request again."

	grant, err := l.lookUp(person, token, operation)

	switch {
	case err != nil || grant == nil:
		return exit.New(exit.Failure, unknown+" hep couldn't read your permission for it either. "+check)
	case grant.FirstExchangedAt != nil && grant.State == accountapi.RunGrantOpen:
		return exit.New(exit.Failure, unknown+" Your permission is open and Brain has used it, so the run "+
			"started. "+check)
	case grant.State == accountapi.RunGrantOpen:
		return exit.New(exit.Failure, fmt.Sprintf("%s Your permission is open and not used yet; it lapses "+
			"unused at %s. %s", unknown, grant.FirstExchangeBy.Local().Format(time.Kitchen), check))
	default:
		return exit.New(
			exit.Failure,
			unknown+" Your permission is "+terminalText(grant.State)+", so the run can make no "+
				"further calls. "+check,
		)
	}
}
