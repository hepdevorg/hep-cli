package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/hepdevorg/hepflows/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// flowsKeyVariable holds a hep-v1- key that replaces hep's sign-in for
// `hep flows`, for scripts and agents without a person's sign-in.
const flowsKeyVariable = "HEP_FLOWS_API_KEY"

func flowsCommand(env *Env) *cobra.Command {
	var envName string

	group := &cobra.Command{
		Use:   "flows",
		Short: "Build, test, promote and run hepos Flows workflows",
		Long: "Work with hepos Flows from the terminal: the console, the CLI and MCP edit the same draft. " +
			"Commands use hep's sign-in (`hep login`, audience hepw-api) or a hep-v1- key in " + flowsKeyVariable +
			". Every command takes --json.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return exit.New(exit.Usage, "unknown Flows command; run `hep flows --help`")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")

	f := flowsCommands{env: env, envName: &envName}
	group.AddCommand(
		f.list(), f.get(), f.pull(), f.push(), f.validate(), f.version(), f.test(), f.promote(), f.rollback(),
		f.run(), f.runs(), f.logs(), f.cancel(), f.triggers(), f.secrets(), f.usage(),
	)

	return group
}

type flowsCommands struct {
	env     *Env
	envName *string
}

// flowsRun is one `hep flows` command's API client and environment.
type flowsRun struct {
	env     *Env
	cmd     *cobra.Command
	api     *client.Client
	profile gateway.Profile
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error
}

// command builds a Flows subcommand: argument count checks, the client and
// the error mapping live here.
func (f flowsCommands) command(
	use, short string, minArgs, maxArgs int, run func(*flowsRun, []string) error,
) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) < minArgs || len(args) > maxArgs {
				return exit.New(exit.Usage, "usage: hep flows "+use)
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := newFlowsRun(f.env, cmd, *f.envName)
			if err != nil {
				return err
			}

			return flowsError(run(r, args))
		},
	}
}

func newFlowsRun(env *Env, cmd *cobra.Command, envName string) (*flowsRun, error) {
	profile, err := lookupProfile(env, envName)
	if err != nil {
		return nil, err
	}

	r := &flowsRun{env: env, cmd: cmd, profile: profile, now: time.Now, sleep: sleepContext}
	httpClient := &http.Client{Timeout: 90 * time.Second}

	if hooks := env.Gateway; hooks != nil {
		if hooks.HTTP != nil {
			*httpClient = *hooks.HTTP
		}

		if hooks.Now != nil {
			r.now = hooks.Now
		}

		if hooks.Sleep != nil {
			r.sleep = hooks.Sleep
		}
	}

	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for Flows requests")
	}

	credential, err := flowsCredential(env, cmd, envName, profile)
	if err != nil {
		return nil, err
	}

	r.api = client.New(profile.FlowsAPI, credential, client.WithHTTPClient(httpClient))

	return r, nil
}

// flowsCredential is the key in HEP_FLOWS_API_KEY, or hepw-api access
// tokens of hep's sign-in, every one from the sign-in the first came from.
func flowsCredential(env *Env, cmd *cobra.Command, envName string, profile gateway.Profile) (client.Option, error) {
	if key, set := env.Source[flowsKeyVariable]; set {
		key = strings.TrimSpace(key)
		if !validFlowsKey(key) {
			return nil, exit.New(exit.Auth, flowsKeyVariable+" is not a hep-v1- key")
		}

		return client.WithAPIKey(key), nil
	}

	if env.Keyring == nil {
		return nil, credentials.ErrUnavailable
	}

	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	var signIn string

	return client.WithToken(func(ctx context.Context) (string, error) {
		minted, err := run.service.Mint(ctx, profile, gateway.AudienceFlows, signIn, "")
		if err != nil {
			return "", err
		}

		signIn = minted.Session.ID

		return minted.Access.Token, nil
	}), nil
}

// validFlowsKey accepts hep-v1- followed by printable ASCII without spaces,
// so the key fits one Authorization header. Only HEP_FLOWS_API_KEY uses it:
// hepflows still verifies only hep-v1- keys (hep-cli#65 moves flows to hep_).
func validFlowsKey(key string) bool {
	rest, ok := strings.CutPrefix(key, "hep-v1-")
	if !ok || rest == "" || len(key) > maxKey {
		return false
	}

	for i := range len(rest) {
		if rest[i] <= ' ' || rest[i] > '~' {
			return false
		}
	}

	return true
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (r *flowsRun) json() bool { return jsonOutput(r.cmd) }

func (r *flowsRun) print(format string, args ...any) {
	fmt.Fprintf(r.cmd.OutOrStdout(), format, args...)
}

// runURL is a Run's page in the Flows console.
func (r *flowsRun) runURL(id string) string { return r.profile.FlowsConsole + "/runs/" + id }

// workflow resolves a Workflow by ID or slug, archived ones included.
func (r *flowsRun) workflow(ctx context.Context, ref string) (client.Workflow, error) {
	if looksLikeID(ref) {
		return r.api.GetWorkflow(ctx, ref)
	}

	// The default listing leaves out archived Workflows; look there last.
	for _, state := range []string{"", "archived"} {
		workflows, err := r.api.ListWorkflows(ctx, state)
		if err != nil {
			return client.Workflow{}, err
		}

		for _, w := range workflows {
			if w.Slug == ref {
				return w, nil
			}
		}
	}

	// The reference is not echoed: it may be a pasted secret.
	return client.Workflow{}, &flowsFailure{
		code: exit.NotFound, problem: "not_found",
		message: "No workflow has that ID or slug.", next: "hep flows ls",
	}
}

// looksLikeID reports whether ref is a UUID, the form of Workflow IDs.
func looksLikeID(ref string) bool {
	if len(ref) != 36 {
		return false
	}

	for i, c := range ref {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}

	return true
}

// parseVersion reads "v6" or "6".
func parseVersion(arg string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(arg, "v"))
	if err != nil || n < 1 {
		return 0, exit.New(exit.Usage, "a version is a number such as v6")
	}

	return n, nil
}

// flowsFailure is a refused Flows command: its exit code, the API's stable
// problem code, the message and the command that comes next, if any.
type flowsFailure struct {
	code    exit.Code
	problem string
	message string
	next    string
}

func (f *flowsFailure) Error() string { return f.message }

func (f *flowsFailure) Unwrap() error { return &exit.Error{Code: f.code, Err: errors.New(f.message)} }

// jsonError is a --json error document's error object, its members always
// in this order; problem and next only for a Flows refusal.
type jsonError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Problem string `json:"problem,omitempty"`
	Next    string `json:"next,omitempty"`
}

// flowsMessages are what hep says for each problem code of the Flows API.
var flowsMessages = map[string]struct {
	code    exit.Code
	message string
}{
	"unauthenticated":          {exit.Auth, "Flows did not accept the credential; run `hep login` again"},
	"invalid_signature":        {exit.Auth, "Flows did not accept the credential; run `hep login` again"},
	"owner_required":           {exit.Auth, "Only the workflow's owner or a workspace admin can do that."},
	"member_required":          {exit.Auth, "Only a workspace member can do that; a service key cannot."},
	"role_required":            {exit.Auth, "Your workspace role does not allow that."},
	"forbidden":                {exit.Auth, "Flows refused the request."},
	"scope_insufficient":       {exit.Auth, "The key's scope does not allow that."},
	"product_inactive":         {exit.Blocked, "Flows is not turned on in this workspace."},
	"projection_pending":       {exit.Blocked, "Flows is still setting up this workspace; try again shortly."},
	"not_found":                {exit.NotFound, "Not found."},
	"revision_conflict":        {exit.Conflict, "The draft changed since you pulled it."},
	"slug_taken":               {exit.Conflict, "That slug is taken in this workspace."},
	"test_required":            {exit.Blocked, "The version has no passing test run."},
	"already_active":           {exit.Blocked, "That version is already active."},
	"no_previous_version":      {exit.Blocked, "There is no previous active version to roll back to."},
	"no_active_version":        {exit.Blocked, "The workflow has no active version; promote one first."},
	"workflow_archived":        {exit.Blocked, "The workflow is archived."},
	"workflow_paused":          {exit.Blocked, "The workflow is paused."},
	"run_finished":             {exit.Blocked, "The run has already finished."},
	"recursion_depth_exceeded": {exit.Blocked, "The run would nest workflows too deeply."},
	"credential_missing":       {exit.Blocked, "The workflow has no credential; choose one in the console."},
	"credential_not_allowed":   {exit.Blocked, "The workspace policy no longer allows the workflow's credential."},
	"budget_exceeded":          {exit.Blocked, "The workspace's token budget is spent."},
	"draft_invalid":            {exit.Usage, "The draft has errors."},
	"validation_failed":        {exit.Usage, "The draft has errors."},
	"invalid_cron":             {exit.Usage, "That is not a valid cron expression."},
	"invalid_timezone":         {exit.Usage, "That is not an IANA time zone."},
	"schedule_too_frequent":    {exit.Usage, "The schedule fires too often."},
	"unknown_member":           {exit.Usage, "No workspace member has that ID."},
	"invalid_input":            {exit.Usage, "The input is not valid JSON for this workflow."},
	"invalid_request":          {exit.Usage, "Flows refused the request as invalid."},
	"if_revision_required":     {exit.Usage, "Flows needs the draft revision to save it."},
	"body_too_large":           {exit.Usage, "The request is too large."},
}

// flowsError maps an API refusal to its exit code and message. Server
// detail is not echoed: messages are hep's own.
func flowsError(err error) error {
	if err == nil {
		return nil
	}

	if _, ok := errors.AsType[*exit.Error](err); ok {
		return err
	}

	problem, ok := errors.AsType[*client.Problem](err)
	if !ok {
		if errors.Is(err, context.Canceled) {
			return context.Canceled
		}

		return exit.With(exit.Failure, err)
	}

	if known, ok := flowsMessages[problem.Code]; ok {
		return &flowsFailure{code: known.code, problem: problem.Code, message: known.message}
	}

	code := exit.Failure

	switch problem.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		code = exit.Usage
	case http.StatusUnauthorized, http.StatusForbidden:
		code = exit.Auth
	case http.StatusNotFound:
		code = exit.NotFound
	case http.StatusConflict:
		code = exit.Conflict
	}

	return &flowsFailure{
		code: code, problem: "http_" + strconv.Itoa(problem.Status),
		message: fmt.Sprintf("Flows request failed (HTTP %d)", problem.Status),
	}
}

// flowsText makes server text safe for a terminal: control and other
// non-graphic characters are escaped, quotes and spaces kept.
func flowsText(value string) string {
	var b strings.Builder

	for _, c := range value {
		if c == ' ' || unicode.IsGraphic(c) {
			b.WriteRune(c)

			continue
		}

		quoted := strconv.QuoteRune(c)
		b.WriteString(quoted[1 : len(quoted)-1])
	}

	return b.String()
}

// seconds is a duration in milliseconds as "7.1 s".
func seconds(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64) + " s" }

// ago is how long before now t was, as "2 h ago".
func ago(now, t time.Time) string {
	d := now.Sub(t)

	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " min ago"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + " h ago"
	default:
		return strconv.Itoa(int(d.Hours()/24)) + " d ago"
	}
}

// when is t in zone (UTC when unknown) as "Mon 30 Nov 09:00 Europe/Lisbon".
func when(t time.Time, zone string) string {
	location, err := time.LoadLocation(zone)
	if err != nil || zone == "" {
		location, zone = time.UTC, "UTC"
	}

	return t.In(location).Format("Mon 2 Jan 15:04") + " " + zone
}
