package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"

	"github.com/hepdevorg/hep-cli/internal/approvals"
	"github.com/hepdevorg/hep-cli/internal/capture"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// ApprovalsHooks replaces hepos Approvals dependencies in tests.
type ApprovalsHooks struct {
	// HTTP replaces the API HTTP client; hep still refuses redirects.
	HTTP *http.Client
	// Now replaces the clock for `hep approvals wait` and `answers`.
	Now func() time.Time
	// Sleep replaces the pause between two reads of `hep approvals answers --wait`.
	Sleep func(ctx context.Context, pause time.Duration) error
	// Browser replaces the Chrome `hep approvals capture` renders with.
	Browser func(ctx context.Context) (capture.Browser, error)
	// Preview replaces the HTTP client that reads a preview's build proof.
	Preview *http.Client
}

const (
	// approvalsKeyVariable is the explicit API key override.
	approvalsKeyVariable = "HEP_APPROVALS_API_KEY"
	// defaultWait is how long `hep approvals wait` waits by default.
	defaultWait = 10 * time.Minute
	// maxText bounds one line of server text hep prints.
	maxText = 4096
)

// The outcomes of wait and check, by exit code.
const (
	outcomeApproved = "approved"
	outcomeWaiting  = "waiting"
	outcomeRejected = "rejected"
	outcomeStale    = "stale_capture"
)

// outcomeCode is each outcome's exit code; outcomeRank orders them, worst
// first, for a check of several proposals.
var (
	outcomeCode = map[string]exit.Code{
		outcomeApproved: exit.OK, outcomeWaiting: exit.Waiting, outcomeRejected: exit.Rejected,
		outcomeStale: exit.StaleCapture,
	}
	outcomeRank = []string{outcomeRejected, outcomeStale, outcomeWaiting, outcomeApproved}
)

func approvalsCommand(env *Env) *cobra.Command {
	var envName string

	command := &cobra.Command{
		Use:   "approvals",
		Short: "Propose visual changes to hepos Approvals and check their approval",
		Long: "Capture a visual change into a local bundle, submit it as a revision of a proposal, follow its " +
			"review, and check that an approval still covers the local HEAD. Run `hep login` (device sign-in), " +
			"store a scoped workspace key (hep_, from Accounts → Workspace → API keys) with " +
			"`hep key store approvals`, or set " + approvalsKeyVariable + " to one. " +
			"Attestations and offline verification are not in this build.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	command.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.AddCommand(
		approvalsCaptureCommand(env, &envName),
		approvalsProposeCommand(env, &envName),
		approvalsStatusCommand(env, &envName),
		approvalsWaitCommand(env, &envName),
		approvalsAnswersCommand(env, &envName),
		approvalsReplyCommand(env, &envName),
		approvalsUpdateCommand(env, &envName),
		approvalsCheckCommand(env, &envName),
		approvalsWithdrawCommand(env, &envName),
		approvalsIgnoreCommand(env, &envName),
		approvalsProjectsCommand(env, &envName),
	)

	return command
}

// approvalsRun is the shared state of one approvals command.
type approvalsRun struct {
	env     *Env
	cmd     *cobra.Command
	client  *hepa.Client
	profile gateway.Profile
	now     func() time.Time
	cwd     string
}

func newApprovalsRun(env *Env, cmd *cobra.Command, envName string) (*approvalsRun, error) {
	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	bearer, err := approvalsBearer(env, cmd, profile)
	if err != nil {
		return nil, err
	}

	var httpClient *http.Client

	if env.Approvals != nil {
		httpClient = env.Approvals.HTTP
	}

	client, err := hepa.New(profile.ApprovalsAPI, httpClient, bearer)
	if err != nil {
		return nil, err
	}

	run := &approvalsRun{
		env: env, cmd: cmd, profile: profile, now: approvalsClock(env),
		client: client,
	}

	if env.Getwd != nil {
		if run.cwd, err = env.Getwd(); err != nil {
			return nil, err
		}
	}

	return run, nil
}

// approvalsClock is the clock of the approvals commands.
func approvalsClock(env *Env) func() time.Time {
	if env.Approvals != nil && env.Approvals.Now != nil {
		return env.Approvals.Now
	}

	return time.Now
}

func (r *approvalsRun) out() io.Writer { return r.cmd.OutOrStdout() }

// consoleURL is where people review the revision of the proposal.
func (r *approvalsRun) consoleURL(id, revision string) string {
	return r.profile.ApprovalsConsole + "/proposals/" + url.PathEscape(id) + "/revisions/" + url.PathEscape(revision)
}

// apiError gives an api failure its exit code.
func apiError(err error) error {
	problem, ok := errors.AsType[*hepa.Problem](err)
	if !ok {
		return err
	}

	switch problem.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return exit.With(exit.Auth, err)
	case http.StatusNotFound:
		return exit.With(exit.NotFound, err)
	case http.StatusConflict:
		return exit.With(exit.Conflict, err)
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity:
		return exit.With(exit.Usage, err)
	default:
		return err
	}
}

// proposalArg reads the one proposal id argument; an invalid id is not
// echoed.
func proposalArg(cmd *cobra.Command, args []string) error {
	if len(args) != 1 {
		return exit.New(exit.Usage, fmt.Sprintf("%s takes one proposal id (got %d arguments)", cmd.CommandPath(),
			len(args)))
	}

	return checkProposalID(args[0])
}

func checkProposalID(id string) error {
	if !manifest.IsProposalID(id) {
		return exit.New(exit.Usage, "a proposal id is lowercase letters, digits and dashes (at most 80)")
	}

	return nil
}

func checkRevision(revision string) error {
	if !manifest.IsSHA256(revision) {
		return exit.New(exit.Usage, "--revision is a revision hash: 64 lowercase hex digits")
	}

	return nil
}

// clean makes server text safe to print, keeping its lines.
func clean(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = gateway.Clean(line, maxText)
	}

	return strings.Join(lines, "\n    ")
}

// ---------------------------------------------------------------- propose

type proposeFlags struct {
	extras  extrasFlags
	policy  string
	blocks  []string
	pr      int
	project string
	// labelled is whether --project was given: without it the proposal keeps
	// its explicit project; an empty --project clears it.
	labelled bool
}

// proposeReport is what propose prints.
type proposeReport struct {
	ProposalID string `json:"proposal_id"`
	Revision   string `json:"revision"`
	Verdict    string `json:"verdict"`
	ConsoleURL string `json:"console_url"`
	Uploaded   int    `json:"uploaded"`
}

func approvalsProposeCommand(env *Env, envName *string) *cobra.Command {
	var flags proposeFlags

	command := &cobra.Command{
		Use:   "propose [DIR]",
		Short: "Upload a capture bundle's missing artifacts and submit it as a revision of its proposal",
		Long: "Submit the capture bundle in DIR (default: the working directory; manifest.json and " +
			"artifacts/sha256/<hex>) as a revision: upload the artifacts the api lacks, submit, optionally link " +
			"a pull request of the manifest's repository and hepos Todo items that wait for the approval. " +
			"--policy binds the manifest to a policy, which rewrites manifest.json (a new revision).",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 1 {
				return exit.New(exit.Usage, fmt.Sprintf("%s takes at most one bundle directory (got %d arguments)",
					cmd.CommandPath(), len(args)))
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			flags.labelled = cmd.Flags().Changed("project")

			return propose(env, cmd, *envName, args, flags)
		},
	}

	command.Flags().StringVar(&flags.policy, "policy", "", "Bind the manifest to this policy (a UUID)")
	command.Flags().StringSliceVar(&flags.blocks, "blocks", nil,
		"hepos Todo items that wait for the approval (HEP-482,HEP-7)")
	command.Flags().IntVar(&flags.pr, "pr", 0, "Link the pull request with this number in the manifest's repository")
	command.Flags().StringVar(&flags.project, "project", "",
		"Assign the proposal to an existing project, named by its name, slug or alias (empty clears it)")
	flags.extras.register(command)

	return command
}

// propose checks the flags and opens the bundle before setting up authentication,
// so a stray argument is a usage error that names nothing.
func propose(env *Env, cmd *cobra.Command, envName string, args []string, flags proposeFlags) (err error) {
	if flags.pr < 0 {
		return exit.New(exit.Usage, "--pr is a pull request number")
	}

	if flags.policy != "" && !manifest.IsUUID(flags.policy) {
		return exit.New(exit.Usage, "--policy is a policy id: a lowercase UUID")
	}

	if _, err = flags.extras.parse(cmd); err != nil {
		return err
	}

	cwd := ""
	if env.Getwd != nil {
		if cwd, err = env.Getwd(); err != nil {
			return err
		}
	}

	dir := cwd
	if len(args) == 1 {
		dir = args[0]
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
	}

	bundle, err := approvals.OpenBundle(dir)
	if err != nil {
		return bundleError(err)
	}

	defer func() { err = errors.Join(err, bundle.Close()) }()

	// Only the server knows whether an unchanged historical revision already
	// exists. A policy edit changes its digest and must meet the new rules.
	if flags.policy != "" && flags.policy != bundle.Manifest.PolicyID {
		if err := bundle.Manifest.ValidateSubmission(); err != nil {
			return bundleError(fmt.Errorf("%w: %s: %w; regenerate the bundle with `hep approvals capture`",
				approvals.ErrBundle, manifest.BundleManifest, err))
		}
	}

	run, err := newApprovalsRun(env, cmd, envName)
	if err != nil {
		return err
	}

	return run.propose(cmd.Context(), bundle, flags)
}

func (r *approvalsRun) propose(ctx context.Context, bundle *approvals.Bundle, flags proposeFlags) error {
	if flags.policy != "" {
		if err := bundle.SetPolicy(flags.policy); err != nil {
			return bundleError(err)
		}
	}

	media, err := bundle.Media()
	if err != nil {
		return bundleError(err)
	}

	submission := hepa.Submission{Manifest: bundle.Raw}
	if flags.pr > 0 {
		submission.PR = &hepa.PullRequest{Repository: bundle.Manifest.Source.Repository, Number: flags.pr}
	}

	if submission.Extras, err = flags.extras.parse(r.cmd); err != nil {
		return err
	}

	if flags.labelled {
		submission.Project = &flags.project
	}

	for _, block := range flags.blocks {
		if block = strings.TrimSpace(block); block != "" {
			submission.Blocks = append(submission.Blocks, block)
		}
	}

	id := bundle.Manifest.ProposalID

	result, err := r.client.Submit(ctx, id, bundle.Revision, submission)

	uploaded := 0

	if problem, ok := errors.AsType[*hepa.Problem](err); ok && problem.Code == hepa.MissingArtifacts {
		if uploaded, err = r.upload(ctx, bundle, media, problem.Missing); err != nil {
			return err
		}

		result, err = r.client.Submit(ctx, id, bundle.Revision, submission)
	}

	if problem, ok := errors.AsType[*hepa.Problem](err); ok && problem.Code == hepa.ProjectUnknown {
		return unknownProject(problem.Projects)
	}

	if err != nil {
		return apiError(err)
	}

	if submission.PR != nil {
		if err = r.linked(ctx, *submission.PR, id); err != nil {
			return err
		}
	}

	r.remember(id, bundle.Revision)

	report := proposeReport{
		ProposalID: id, Revision: bundle.Revision, Verdict: result.Verdict,
		ConsoleURL: r.consoleURL(id, bundle.Revision), Uploaded: uploaded,
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	_, err = fmt.Fprintf(r.out(), "Proposed %s revision %s (%d artifacts uploaded): %s\nReview: %s\n", id,
		bundle.Revision, uploaded, gateway.Clean(result.Verdict, 64), report.ConsoleURL)

	return err
}

// upload sends each missing artifact the api named; it refuses names the
// manifest does not reference.
func (r *approvalsRun) upload(
	ctx context.Context,
	bundle *approvals.Bundle,
	media map[string]string,
	missing []string,
) (int, error) {
	for _, sum := range missing {
		kind, ok := media[sum]
		if !ok {
			return 0, errors.New("hepos Approvals asked for an artifact the manifest does not reference")
		}

		file, size, err := bundle.Artifact(sum)
		if err != nil {
			return 0, bundleError(err)
		}

		err = r.client.PutBlob(ctx, sum, kind, size, file)
		if err = errors.Join(err, file.Close()); err != nil {
			return 0, apiError(err)
		}
	}

	return len(missing), nil
}

// linked confirms the api linked the proposal to the pull request: a
// repeated submission of a stored revision answers without linking.
func (r *approvalsRun) linked(ctx context.Context, pr hepa.PullRequest, id string) error {
	entries, err := r.client.PullRequestGate(ctx, pr)
	if err != nil {
		return apiError(err)
	}

	for _, entry := range entries {
		if entry.ProposalID == id {
			return nil
		}
	}

	return exit.New(exit.Conflict, "the revision was stored before, and hepos Approvals did not link it to "+
		gateway.Clean(pr.Repository, maxText)+" pull request "+strconv.Itoa(pr.Number)+
		"; submit a new revision to link it")
}

// bundleError makes a bundle hep cannot submit a usage error.
func bundleError(err error) error {
	if errors.Is(err, approvals.ErrBundle) {
		return exit.With(exit.Usage, err)
	}

	return err
}

// ---------------------------------------------------------------- status

func approvalsStatusCommand(env *Env, envName *string) *cobra.Command {
	var revision string

	command := &cobra.Command{
		Use:   "status ID",
		Short: "Show a proposal, or one revision with its decisions, commit and covered paths",
		Args:  proposalArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if revision != "" {
				if err := checkRevision(revision); err != nil {
					return err
				}
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			if revision != "" {
				return run.revisionStatus(cmd.Context(), args[0], revision)
			}

			return run.status(cmd.Context(), args[0])
		},
	}

	command.Flags().StringVar(&revision, "revision", "", "Show this revision (a revision hash)")

	return command
}

// proposalStatus is a proposal with its current revision, as Approvals'
// MCP status answers it.
type proposalStatus struct {
	hepa.Proposal

	Revision *hepa.Revision `json:"revision,omitempty"`
}

func (r *approvalsRun) status(ctx context.Context, id string) error {
	proposal, err := r.client.Proposal(ctx, id)
	if err != nil {
		return apiError(err)
	}

	status := proposalStatus{Proposal: proposal}

	if manifest.IsSHA256(proposal.CurrentRevision) {
		view, err := r.client.Revision(ctx, id, proposal.CurrentRevision)
		if err != nil {
			return apiError(err)
		}

		// A revision submitted between the two reads makes the first one's
		// current revision an old one: never present it as current.
		if !view.Current {
			return errors.New("the proposal changed while hep read it; run status again")
		}

		// The proposal's verdict, tally and the current revision's history
		// entry come from the revision read, so a decision between the two
		// reads cannot show two verdicts.
		defer r.heard(id, view.Revision, view.Decisions)

		status.Verdict, status.Tally = view.Verdict, view.Tally
		status.WinningOptionID = view.WinningOptionID

		for i := range status.Revisions {
			if status.Revisions[i].Revision == view.Revision {
				status.Revisions[i].Verdict = view.Verdict
				status.Revisions[i].WinningOptionID = view.WinningOptionID
				status.Revisions[i].EvidenceState = view.EvidenceState
			}
		}

		status.Revision = &view
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, status)
	}

	var text strings.Builder

	fmt.Fprintf(&text, "%s: %s\nState: %s\n", id, gateway.Clean(proposal.Title, maxText),
		gateway.Clean(proposal.State, 64))

	for _, pr := range proposal.PullRequests {
		fmt.Fprintf(&text, "Pull request: %s#%d\n", gateway.Clean(pr.Repository, maxText), pr.Number)
	}

	if len(proposal.Blocks) > 0 {
		fmt.Fprintf(&text, "Blocks: %s\n", gateway.Clean(strings.Join(proposal.Blocks, ", "), maxText))
	}

	writeAttached(&text, proposal.Metadata, proposal.Webhook)

	if status.Revision != nil {
		r.writeRevision(&text, id, status.Revision)
	}

	_, err = io.WriteString(r.out(), text.String())

	return err
}

func (r *approvalsRun) revisionStatus(ctx context.Context, id, revision string) error {
	view, err := r.client.Revision(ctx, id, revision)
	if err != nil {
		return apiError(err)
	}

	defer r.heard(id, view.Revision, view.Decisions)

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, view)
	}

	var text strings.Builder

	r.writeRevision(&text, id, &view)

	_, err = io.WriteString(r.out(), text.String())

	return err
}

func (r *approvalsRun) writeRevision(text *strings.Builder, id string, view *hepa.Revision) {
	revision := gateway.Clean(view.Revision, 64)

	fmt.Fprintf(text, "%s revision %s: %s (evidence %s, %d of %d approvals, current: %t)\n", id, revision,
		gateway.Clean(view.Verdict, 64), gateway.Clean(view.EvidenceState, 64), view.Tally.Approvals,
		view.Policy.Required, view.Current)
	fmt.Fprintf(text, "Commit: %s %s\n", gateway.Clean(view.Repository, maxText), gateway.Clean(view.Commit, 64))

	for _, c := range view.Covered {
		fmt.Fprintf(text, "Covered: %s (tree %s)\n", gateway.Clean(c.Path, maxText), gateway.Clean(c.Tree, 64))
	}

	if view.PreviouslyApprovedOptionID != "" {
		fmt.Fprintf(text, "Previously approved option: %s\n", gateway.Clean(view.PreviouslyApprovedOptionID, 32))
	}

	writeDecisions(text, view.WinningOptionID, view.ApprovedScreens, view.Decisions)
	fmt.Fprintf(text, "Review: %s\n", r.consoleURL(id, revision))
}

func writeDecisions(text *strings.Builder, winner string, screens []hepa.ScreenDecision, decisions []hepa.Decision) {
	if winner != "" {
		fmt.Fprintf(text, "Winning option: %s\n", gateway.Clean(winner, 32))
	}

	for _, s := range screens {
		if s.OptionID != "" {
			fmt.Fprintf(text, "Chosen design of %s: %s\n", gateway.Clean(s.ID, 32), gateway.Clean(s.OptionID, 32))
		}
	}

	for _, d := range decisions {
		fmt.Fprintf(text, "%s by %s", gateway.Clean(d.Decision, 64), gateway.Clean(d.DeciderName, maxText))

		if d.OptionID != "" {
			fmt.Fprintf(text, " (option %s)", gateway.Clean(d.OptionID, 32))
		}

		if d.Comment != "" {
			fmt.Fprintf(text, ":\n    %s", clean(d.Comment))
		}

		text.WriteString("\n")
	}
}

// ---------------------------------------------------------------- wait

// waitReport is what wait prints.
type waitReport struct {
	ProposalID string `json:"proposal_id"`
	Revision   string `json:"revision"`
	Verdict    string `json:"verdict"`
	Outcome    string `json:"outcome"`
	// EvidenceState is the revision's evidence once decided ("intact").
	EvidenceState   string          `json:"evidence_state,omitempty"`
	ConsoleURL      string          `json:"console_url"`
	Decisions       []hepa.Decision `json:"decisions"`
	WinningOptionID string          `json:"winning_option_id,omitempty"`
	// ApprovedScreens name the design chosen of each screen, when one has several.
	ApprovedScreens []hepa.ScreenDecision `json:"approved_screens,omitempty"`
	Stale           []approvals.StalePath `json:"stale"`
	Head            string                `json:"head,omitempty"`
	Superseded      bool                  `json:"superseded"`
	TimedOut        bool                  `json:"timed_out"`
}

func approvalsWaitCommand(env *Env, envName *string) *cobra.Command {
	var (
		revision string
		timeout  time.Duration
	)

	command := &cobra.Command{
		Use:   "wait ID --revision R",
		Short: "Wait for a decision on one revision; exit 0 approved, 7 timeout, 8 rejected, 9 stale capture",
		Long: "Wait until the revision's verdict leaves pending, another revision supersedes it, or --timeout " +
			"passes. An approved design choice reports the winning option (or the design chosen of each screen), not approval to merge code. " +
			"Other approvals are checked against the local HEAD as `hep approvals check` does: a covered path " +
			"that changed since capture exits 9 (stale_capture). Exit 0 approved, 7 still pending, 8 changes " +
			"requested, superseded, withdrawn or invalidated (with the reviewers' comments).",
		Args: proposalArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkRevision(revision); err != nil {
				return err
			}

			if timeout <= 0 {
				return exit.New(exit.Usage, "--timeout must be positive")
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			return run.wait(cmd.Context(), args[0], revision, timeout)
		},
	}

	command.Flags().StringVar(&revision, "revision", "", "The revision to wait for (a revision hash)")
	command.Flags().DurationVar(&timeout, "timeout", defaultWait, "How long to wait")

	return command
}

func (r *approvalsRun) wait(ctx context.Context, id, revision string, timeout time.Duration) error {
	report := waitReport{
		ProposalID: id, Revision: revision, Verdict: hepa.Pending, ConsoleURL: r.consoleURL(id, revision),
	}
	deadline := r.now().Add(timeout)

	for {
		remaining := deadline.Sub(r.now())
		if remaining <= 0 {
			report.TimedOut = true

			break
		}

		seconds := min(int(math.Ceil(remaining.Seconds())), hepa.MaxWait)

		// The outstanding call is bounded by what is left of --timeout: a
		// decision after the cutoff is not waited for.
		poll, cancel := context.WithTimeout(ctx, remaining)
		answer, err := r.client.Wait(poll, id, revision, seconds)
		expired := errors.Is(poll.Err(), context.DeadlineExceeded) && ctx.Err() == nil

		cancel()

		if err != nil && expired {
			report.Verdict, report.TimedOut = hepa.Pending, true

			break
		}

		if err != nil {
			return apiError(err)
		}

		report.Verdict, report.Superseded, report.TimedOut = answer.Verdict, answer.Superseded, answer.TimedOut

		if answer.Superseded || answer.Verdict != hepa.Pending {
			break
		}
	}

	switch {
	case report.Superseded:
		report.Outcome = outcomeRejected
	case report.Verdict == hepa.Pending:
		report.Outcome = outcomeWaiting
	default:
		// The reads that establish the decision are bounded by the same
		// --timeout: a decision not established by then is still waiting.
		final, cancel := context.WithTimeout(ctx, max(deadline.Sub(r.now()), 0))
		err := r.decided(final, &report)
		expired := errors.Is(final.Err(), context.DeadlineExceeded) && ctx.Err() == nil

		cancel()

		if err != nil && expired {
			report = waitReport{
				ProposalID: id, Revision: revision, Verdict: hepa.Pending, ConsoleURL: report.ConsoleURL,
				Outcome: outcomeWaiting, TimedOut: true,
			}
		} else if err != nil {
			return err
		}
	}

	if err := r.printWait(report); err != nil {
		return err
	}

	r.heard(id, revision, report.Decisions)

	return outcomeError(report.Outcome, waitMessage(report))
}

// decided completes the report of a revision whose verdict left pending.
// The revision view settles superseded, pending and rejected revisions and
// carries the comments and any winning option. For code, one gate snapshot
// decides verdict, evidence, content and the rule's coverage together, since the
// verdict may change between the two reads.
func (r *approvalsRun) decided(ctx context.Context, report *waitReport) error {
	view, err := r.client.Revision(ctx, report.ProposalID, report.Revision)
	if err != nil {
		return apiError(err)
	}

	report.Decisions = view.Decisions
	if !classify(report, !view.Current, view.Verdict, view.EvidenceState) {
		return nil
	}

	// A choice approves a design, not the code at HEAD. Use the winner from
	// this current, intact revision, never a vote or an earlier poll.
	if view.WinningOptionID != "" {
		report.WinningOptionID, report.Outcome = view.WinningOptionID, outcomeApproved

		return nil
	}

	if slices.ContainsFunc(view.ApprovedScreens, func(s hepa.ScreenDecision) bool { return s.OptionID != "" }) {
		report.ApprovedScreens, report.Outcome = view.ApprovedScreens, outcomeApproved

		return nil
	}

	gate, err := r.client.Gate(ctx, report.ProposalID)
	if err != nil {
		return apiError(err)
	}

	var entry hepa.GateEntry
	if len(gate) == 1 {
		entry = gate[0]
	}

	// Another revision's verdict never answers for the watched one.
	if entry.Revision != report.Revision {
		report.Superseded, report.Outcome = true, outcomeRejected

		return nil
	}

	if !classify(report, false, entry.Verdict, entry.EvidenceState) {
		// Changes requested since the first read: the comments asking for
		// them are the watched revision's current ones. The rejection is
		// already established, so a failed or late read keeps it.
		if entry.Verdict == hepa.ChangesRequested {
			if view, err = r.client.Revision(ctx, report.ProposalID, report.Revision); err == nil {
				report.Decisions = view.Decisions
			}
		}

		return nil
	}

	if entry.HasOptions {
		return errors.New("the approved design has no winning option in its revision")
	}

	head, git, err := r.head(ctx)
	if err != nil {
		return err
	}

	if err = sameRepository(ctx, git, "", entry.Repository); err != nil {
		return err
	}

	report.Head = head

	if report.Stale, err = approvals.StaleCovered(ctx, git, head, entry.Commit, entry.Covered); err != nil {
		return err
	}

	report.Stale = append(report.Stale, approvals.Uncaptured(entry)...)

	report.Outcome = outcomeApproved
	if len(report.Stale) > 0 {
		report.Outcome = outcomeStale
	}

	return nil
}

// classify records one read's verdict on report and reports whether it is
// an approval with intact evidence; any other read settles the outcome.
func classify(report *waitReport, superseded bool, verdict, evidence string) bool {
	report.Verdict, report.Superseded, report.EvidenceState = verdict, superseded, evidence

	switch {
	case superseded:
		report.Outcome = outcomeRejected
	case verdict == hepa.Pending:
		report.Outcome = outcomeWaiting
	case verdict != hepa.Approved || evidence != hepa.Intact:
		report.Outcome = outcomeRejected
	default:
		return true
	}

	return false
}

func (r *approvalsRun) printWait(report waitReport) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	var text strings.Builder

	fmt.Fprintf(&text, "%s revision %s: %s\n", report.ProposalID, report.Revision, waitMessage(report))
	writeDecisions(&text, report.WinningOptionID, report.ApprovedScreens, report.Decisions)
	writeStale(&text, report.Stale)
	fmt.Fprintf(&text, "Review: %s\n", report.ConsoleURL)

	_, err := io.WriteString(r.out(), text.String())

	return err
}

func waitMessage(report waitReport) string {
	switch {
	case report.Superseded:
		return "superseded by a newer revision; wait for that one"
	case report.Outcome == outcomeWaiting:
		return "still pending; a reviewer decides in the console"
	case report.Outcome == outcomeStale:
		return "approved, but the capture is stale: covered paths changed since; capture and propose again"
	case report.WinningOptionID != "" || len(report.ApprovedScreens) != 0:
		return "design approved, not code"
	case report.Outcome == outcomeApproved:
		return "approved"
	case report.Verdict == hepa.Approved:
		return "approved, but its evidence is " + gateway.Clean(report.EvidenceState, 64)
	default:
		return gateway.Clean(strings.ReplaceAll(report.Verdict, "_", " "), 64)
	}
}

func writeStale(text *strings.Builder, stale []approvals.StalePath) {
	for _, s := range stale {
		fmt.Fprintf(text, "Stale: %s (%s)\n", gateway.Clean(s.Path, maxText), s.Reason)
	}
}

// outcomeError is the exit of an outcome: nil when approved.
func outcomeError(outcome, message string) error {
	code := outcomeCode[outcome]
	if code == exit.OK {
		return nil
	}

	return exit.New(code, message)
}

// sameRepository refuses to compare a revision with a clone of another
// repository than want ("" is the clone's origin): the local HEAD says
// nothing about its content.
func sameRepository(ctx context.Context, git approvals.Git, want, repository string) error {
	if want == "" {
		origin, err := approvals.Repository(ctx, git)
		if err != nil {
			return exit.With(exit.Blocked, err)
		}

		want = origin
	}

	if !strings.EqualFold(want, repository) {
		return exit.New(exit.Blocked, "the revision is of "+gateway.Clean(repository, maxText)+
			", not "+want+"; run hep in a clone of that repository")
	}

	return nil
}

// head resolves the local HEAD; outside a repository the comparison is
// impossible, which is a precondition hep cannot meet.
func (r *approvalsRun) head(ctx context.Context) (string, approvals.Git, error) {
	git := approvals.ExecGit(r.env.Source, r.cwd)

	head, err := approvals.Head(ctx, git)
	if errors.Is(err, approvals.ErrNoWorkTree) {
		return "", nil, exit.With(exit.Blocked, fmt.Errorf("%w: run hep in the repository the capture came from", err))
	}

	return head, git, err
}

// ---------------------------------------------------------------- check

type checkFlags struct {
	revision, repository string
	pr                   int
}

// checkEntry is one proposal's check.
type checkEntry struct {
	ProposalID    string                `json:"proposal_id"`
	Revision      string                `json:"revision"`
	Verdict       string                `json:"verdict"`
	EvidenceState string                `json:"evidence_state"`
	Outcome       string                `json:"outcome"`
	Reason        string                `json:"reason"`
	ConsoleURL    string                `json:"console_url"`
	Stale         []approvals.StalePath `json:"stale"`
}

// checkReport is what check prints.
type checkReport struct {
	Head      string       `json:"head"`
	Outcome   string       `json:"outcome"`
	Proposals []checkEntry `json:"proposals"`
}

func approvalsCheckCommand(env *Env, envName *string) *cobra.Command {
	var flags checkFlags

	command := &cobra.Command{
		Use:   "check [ID] [--revision R] | check --pr N [--repository github.com/<owner>/<repo>]",
		Short: "Check that a proposal's current revision is approved for the local HEAD",
		Long: "Exit 0 only when the current revision of the proposal (or of every proposal linked to the pull " +
			"request) is approved, its evidence intact, and every covered path's tree at the local HEAD is the " +
			"one recorded at capture. Design choices never approve code. Exit 7 pending, 8 design choice, " +
			"changes requested, superseded (or not --revision), " +
			"withdrawn or with evidence lost, 9 stale_capture naming the changed paths, 3 when no proposal is " +
			"linked to the pull request. Attestations are not checked in this build.",
		Args: func(cmd *cobra.Command, args []string) error {
			switch {
			case len(args) > 1:
				return exit.New(exit.Usage, fmt.Sprintf("%s takes at most one proposal id (got %d arguments)",
					cmd.CommandPath(), len(args)))
			case len(args) == 1:
				return checkProposalID(args[0])
			default:
				return nil
			}
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := flags.validate(len(args) == 1); err != nil {
				return err
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			id := ""
			if len(args) == 1 {
				id = args[0]
			}

			return run.check(cmd.Context(), id, flags)
		},
	}

	command.Flags().StringVar(&flags.revision, "revision", "", "Require this revision to be the current one")
	command.Flags().IntVar(&flags.pr, "pr", 0, "Check every proposal linked to this pull request")
	command.Flags().StringVar(&flags.repository, "repository", "",
		"The pull request's repository (default: the origin remote)")

	return command
}

func (flags checkFlags) validate(hasID bool) error {
	switch {
	case hasID == (flags.pr != 0):
		return exit.New(exit.Usage, "check takes a proposal id or --pr, not both")
	case flags.pr < 0:
		return exit.New(exit.Usage, "--pr is a pull request number")
	case flags.revision != "" && !hasID:
		return exit.New(exit.Usage, "--revision needs a proposal id")
	case flags.repository != "" && hasID:
		return exit.New(exit.Usage, "--repository needs --pr")
	case flags.revision != "":
		return checkRevision(flags.revision)
	default:
		return nil
	}
}

func (r *approvalsRun) check(ctx context.Context, id string, flags checkFlags) error {
	head, git, err := r.head(ctx)
	if err != nil {
		return err
	}

	var (
		entries []hepa.GateEntry
		// want is the repository every revision must be of: the pull
		// request's (--repository, for a fork's checkout) or origin's.
		want string
	)

	if id != "" {
		entries, err = r.client.Gate(ctx, id)
	} else {
		pr := hepa.PullRequest{Repository: flags.repository, Number: flags.pr}
		if pr.Repository == "" {
			if pr.Repository, err = approvals.Repository(ctx, git); err != nil {
				return exit.With(exit.Usage, err)
			}
		} else if repository, ok := approvals.GitHubRepository(pr.Repository); ok {
			pr.Repository = repository
		} else {
			return exit.New(exit.Usage, "--repository is github.com/<owner>/<repo>")
		}

		want = pr.Repository

		entries, err = r.client.PullRequestGate(ctx, pr)
		if err == nil && len(entries) == 0 {
			return exit.New(exit.NotFound, "no proposal is linked to "+pr.Repository+" pull request "+
				strconv.Itoa(pr.Number))
		}
	}

	if err != nil {
		return apiError(err)
	}

	for _, gate := range entries {
		if err = sameRepository(ctx, git, want, gate.Repository); err != nil {
			return err
		}
	}

	report := checkReport{Head: head, Proposals: make([]checkEntry, 0, len(entries))}

	for _, gate := range entries {
		entry, err := r.checkEntry(ctx, git, head, gate, flags.revision)
		if err != nil {
			return err
		}

		report.Proposals = append(report.Proposals, entry)
	}

	report.Outcome = worstOutcome(report.Proposals)

	if err = r.printCheck(report); err != nil {
		return err
	}

	return outcomeError(report.Outcome, checkMessage(report))
}

func (r *approvalsRun) checkEntry(
	ctx context.Context,
	git approvals.Git,
	head string,
	gate hepa.GateEntry,
	revision string,
) (checkEntry, error) {
	entry := checkEntry{
		ProposalID: gate.ProposalID, Revision: gate.Revision, Verdict: gate.Verdict,
		EvidenceState: gate.EvidenceState, Stale: []approvals.StalePath{},
		ConsoleURL: r.consoleURL(gate.ProposalID, gate.Revision),
	}

	switch {
	case revision != "" && gate.Revision != revision:
		entry.Outcome, entry.Reason = outcomeRejected, "superseded: the current revision is "+gate.Revision
	case gate.HasOptions:
		entry.Outcome, entry.Reason = outcomeRejected, "design choice: "+strings.ReplaceAll(gate.Verdict, "_", " ")
		if gate.Verdict == hepa.ImplementationRequired {
			entry.Reason = "design approved: use " + commandHint(r.cmd, "hep approvals capture --id "+gate.ProposalID) +
				" without --options and propose the implementation as a new revision"
		}
	case gate.Verdict == hepa.Pending:
		entry.Outcome, entry.Reason = outcomeWaiting, "pending: a reviewer decides in the console"
	case gate.Verdict != hepa.Approved:
		entry.Outcome, entry.Reason = outcomeRejected, strings.ReplaceAll(gate.Verdict, "_", " ")
	case gate.EvidenceState != hepa.Intact:
		entry.Outcome, entry.Reason = outcomeRejected, "approved, but its evidence is "+gate.EvidenceState
	default:
		stale, err := approvals.StaleCovered(ctx, git, head, gate.Commit, gate.Covered)
		if err != nil {
			return entry, err
		}

		stale = append(stale, approvals.Uncaptured(gate)...)

		entry.Outcome, entry.Reason = outcomeApproved, "approved"
		if len(stale) > 0 {
			entry.Stale = stale
			entry.Outcome = outcomeStale
			entry.Reason = "approved, but the capture is stale: covered paths changed since; capture and propose again"
		}
	}

	return entry, nil
}

func worstOutcome(entries []checkEntry) string {
	for _, outcome := range outcomeRank {
		for _, entry := range entries {
			if entry.Outcome == outcome {
				return outcome
			}
		}
	}

	return outcomeApproved
}

func (r *approvalsRun) printCheck(report checkReport) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	var text strings.Builder

	for _, entry := range report.Proposals {
		fmt.Fprintf(&text, "%s revision %s: %s\n", entry.ProposalID, gateway.Clean(entry.Revision, 64),
			gateway.Clean(entry.Reason, maxText))
		writeStale(&text, entry.Stale)

		if entry.Outcome != outcomeApproved {
			fmt.Fprintf(&text, "Review: %s\n", entry.ConsoleURL)
		}
	}

	_, err := io.WriteString(r.out(), text.String())

	return err
}

func checkMessage(report checkReport) string {
	n := 0

	for _, entry := range report.Proposals {
		if entry.Outcome == report.Outcome {
			n++
		}
	}

	switch report.Outcome {
	case outcomeWaiting:
		return fmt.Sprintf("%d proposal(s) still pending a decision", n)
	case outcomeStale:
		return fmt.Sprintf("%d approval(s) cover content the local HEAD no longer has (stale_capture)", n)
	default:
		return fmt.Sprintf("%d proposal(s) not approved", n)
	}
}

// ---------------------------------------------------------------- withdraw

func approvalsWithdrawCommand(env *Env, envName *string) *cobra.Command {
	return &cobra.Command{
		Use:   "withdraw ID",
		Short: "Withdraw a proposal",
		Args:  proposalArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			result, err := run.client.Withdraw(cmd.Context(), args[0])
			if err != nil {
				return apiError(err)
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, result)
			}

			_, err = fmt.Fprintf(run.out(), "Withdrew %s\n", args[0])

			return err
		},
	}
}
