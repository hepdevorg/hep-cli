package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const brainKeyVariable = "HEP_BRAIN_API_KEY"

type brainCommands struct {
	env     *Env
	envName string
	// workspace, when set, is the ID of the only workspace to work in.
	workspace string
	// current is the command's run, once started: every step of one command
	// works with the same credential.
	current *brainRun
	// private is whether this command already checked that its checkout is not
	// a public repository.
	private bool
}

func brainGroup(use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
}

func brainCommand(env *Env) *cobra.Command {
	c := brainCommands{env: env}
	group := brainGroup("brain", "Use the hepos Brain vault and sync project instructions")
	group.Long = "Read and write the live hepos Brain vault, or sync project instructions into a Git checkout. " +
		"Use `hep login` for your workspace. Scoped keys from `hep key store brain` or HEP_BRAIN_API_KEY " +
		"take precedence. Automation keys cannot attest. Some actions require a live person sign-in."
	group.Args = func(_ *cobra.Command, args []string) error {
		if len(args) != 0 {
			return exit.New(exit.Usage, "unknown Brain command; use `hep login` or `hep logout` for the shared "+
				"sign-in, or `hep brain --help` for Brain commands")
		}

		return nil
	}
	group.PersistentFlags().StringVar(&c.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	group.PersistentFlags().StringVar(&c.workspace, "workspace", "", "Only work in the workspace with this `ID` "+
		"(see hep workspaces list --json); exit 10 when the credential is for another one")
	group.AddCommand(
		c.list(),
		c.cat(),
		c.edit(),
		c.write(),
		c.reads(),
		c.scope(),
		c.category(),
		c.show(),
		c.proposals(),
		c.waiting(),
		c.retrieve("context", "Assemble effective Brain context"),
		c.retrieve("recall", "Recall relevant Brain memory"),
		c.search(),
		c.related(),
		c.memory("compare", "Compare a shared Markdown draft with readable Brain entries"),
		c.memory("capture", "Record, link or isolate a shared Brain draft"),
		c.memory("attest", "Report the verified outcome of using a Brain revision"),
		c.memory("challenge", "Dispute a Brain revision or the evidence for an attestation"),
		c.memory("findings", "Report a machine finding with an automation key, without casting a vote"),
		c.memory("resolve-objection", "Resolve a Brain objection with evidence"),
		c.activity(),
		c.revertPreview(),
		c.dream("dream-policy", "Read or update the dream policy for a company or project"),
		c.dream("dream-history", "Read a page of dream runs and their results"),
		c.dreamQueueCommand(),
		c.dreamEstimateCommand(),
		c.dreamRun(),
		c.dreamSeriesCommand(),
		c.dreamDefaultsCommand(),
		c.dreamStop(),
		c.dream("dream-review", "Review one suggestion from a dream run"),
		c.dream("dream-review-reason", "Add, change or clear the reason for your verdict on a dream suggestion"),
		c.promote(),
		c.propose(),
		c.giveEvidence(),
		c.lifecycle("retire", "Retire a personal item without erasing its history"),
		c.lifecycle("restore", "Restore a retired personal item by stable ID"),
		c.lifecycle("confirm", "Confirm that an item is still true"),
		c.health(),
		c.decision(),
		c.imports(),
		c.exports(),
		c.renderCredentials(),
		c.api(),
		c.init(),
		c.sync(),
	)

	return group
}

func printBrainChange(cmd *cobra.Command, changed bool, yes, no string) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Changed bool `json:"changed"`
		}{changed})
	}

	message := no
	if changed {
		message = yes
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), commandHints(cmd, message))

	return err
}

type brainRun struct {
	client  *brainclient.Client
	service *gateway.Service
	profile gateway.Profile
	key     string
	// Pin the sign-in throughout an edit or paginated read, even across token refresh.
	signIn string
	// session is the pinned sign-in once a token was minted; nil with a key.
	session *gateway.Session
	// workspace is the only one requests may reach ("" for any), and confirmed
	// the bearer Brain last said is for it.
	workspace, confirmed string
}

func (c *brainCommands) run(cmd *cobra.Command) (*brainRun, error) {
	if c.current != nil {
		return c.current, nil
	}

	workspace, err := c.expectedWorkspace(cmd)
	if err != nil {
		return nil, err
	}

	profile, err := lookupProfile(c.env, cmd, c.envName)
	if err != nil {
		return nil, err
	}

	key, found, err := envAPIKey(c.env, brainKeyVariable, profile)
	if err != nil {
		return nil, err
	}

	run := &brainRun{client: brainclient.New(profile.BrainAPI), profile: profile, workspace: workspace}
	if !found {
		run.service, err = newHepService(c.env, cmd, "", "")
		if err != nil {
			return nil, err
		}

		key, _, err = storedAPIKey(run.service, profile, gateway.AudienceBrain)
		if err != nil {
			return nil, err
		}
	}

	run.key = string(key)
	c.current = run

	return run, nil
}

// unmoved refuses to go on when the sign-in run used so far is not the current
// one: the person signed in again or switched workspaces.
func (r *brainRun) unmoved(ctx context.Context) error {
	if r.key != "" {
		return nil
	}

	_, err := r.service.Mint(ctx, r.profile, gateway.AudienceBrain, r.signIn, "")

	return r.movedAway(err)
}

// expectedWorkspace is --workspace, "" without it. An empty value is refused:
// a caller that meant to name a workspace must not lose the check.
func (c *brainCommands) expectedWorkspace(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("workspace") {
		return "", nil
	}

	if !brainclient.ValidID(c.workspace) {
		return "", exit.New(exit.Usage, "--workspace takes a workspace ID; see `hep workspaces list --json`")
	}

	return strings.ToLower(c.workspace), nil
}

// confirmWorkspace asks Brain which workspace bearer is for, once per bearer,
// and refuses any but the expected one.
func (r *brainRun) confirmWorkspace(ctx context.Context, bearer string) error {
	if r.workspace == "" || r.confirmed == bearer {
		return nil
	}

	actual, err := r.client.Workspace(ctx, bearer)

	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status != http.StatusUnauthorized {
		if problem.Status == http.StatusForbidden {
			return exit.New(exit.Auth, "Brain does not tell this credential its workspace, so hep did not continue; "+
				"a scoped key needs brain.read for --workspace")
		}

		return exit.New(exit.Failure, "Brain did not confirm the workspace, so hep did not continue")
	}

	if err != nil {
		return err
	}

	if actual != r.workspace {
		return r.wrongWorkspace(actual)
	}

	r.confirmed = bearer

	return nil
}

func (r *brainRun) wrongWorkspace(actual string) error {
	if r.key != "" {
		return exit.New(exit.WrongWorkspace, "the Brain key is for workspace "+actual+", not "+r.workspace+
			"; hep sent it nothing. Use a key of that workspace, or remove the key to use the sign-in")
	}

	return exit.New(exit.WrongWorkspace, "hep's sign-in is now for workspace "+actual+", not "+r.workspace+
		"; hep sent it nothing. Run `hep workspaces use "+r.workspace+" --env "+r.profile.Name+"` to switch back")
}

// movedAway is err, or the refusal of another workspace when the sign-in left
// the expected one: then it is why hep got no token.
func (r *brainRun) movedAway(err error) error {
	if err == nil || r.workspace == "" {
		return err
	}

	session, readErr := r.service.CurrentSession(r.profile)
	if readErr != nil || session.Workspace == "" || strings.EqualFold(session.Workspace, r.workspace) {
		return err
	}

	return r.wrongWorkspace(session.Workspace)
}

func brainRequest[T any](ctx context.Context, run *brainRun, op func(string) (T, error)) (T, error) {
	answer, err := brainBearerRequest(ctx, run, op)

	return answer, brainError(err, run.profile.Name)
}

// brainBearerRequest is the one way to Brain: op gets the run's key or an
// access token of its sign-in, confirmed for the expected workspace first.
func brainBearerRequest[T any](ctx context.Context, run *brainRun, op func(string) (T, error)) (T, error) {
	send := func(bearer string) (T, error) {
		if err := run.confirmWorkspace(ctx, bearer); err != nil {
			var zero T

			return zero, err
		}

		return op(bearer)
	}

	if run.key != "" {
		return send(run.key)
	}

	var rejected string
	for {
		minted, err := run.service.Mint(ctx, run.profile, gateway.AudienceBrain, run.signIn, rejected)
		if err != nil {
			var zero T

			return zero, run.movedAway(err)
		}

		run.signIn, run.session = minted.Session.ID, minted.Session
		token := minted.Access.Token
		answer, err := send(token)

		var problem *brainclient.Problem
		if rejected != "" || !errors.As(err, &problem) || problem.Status != http.StatusUnauthorized {
			return answer, err
		}

		rejected = token
	}
}

// brainNamedFields names the fields Brain's refusal is about, such as a
// frontmatter key that is missing or wrong.
func brainNamedFields(problem *brainclient.Problem) string {
	if len(problem.Fields) == 0 {
		return ""
	}

	return "; Brain names " + strings.Join(problem.Fields, ", ")
}

func brainError(err error, envName string) error {
	var problem *brainclient.Problem
	if !errors.As(err, &problem) {
		return err
	}

	// A render answers 422, a write 409; `hep brain api` reaches either.
	if problem.Code == "file_taken" {
		return errBrainFileTaken(problem.Files, problem.FilesUnlisted,
			problem.Status == http.StatusUnprocessableEntity)
	}

	switch problem.Status {
	case http.StatusUnauthorized:
		return exit.New(
			exit.Auth,
			"hepos Brain could not verify the credential; check your key or `hep workspaces list --env "+envName+"`",
		)
	case http.StatusForbidden:
		if problem.Code == "person_token_required" {
			return exit.New(exit.Auth, "Brain needs a person signed in; use `hep login --env "+envName+
				"` without a scoped key")
		}

		return exit.New(
			exit.Auth,
			"Brain refused access; check your workspace permissions or scoped key",
		)
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "Brain resource not found")
	case http.StatusConflict, http.StatusPreconditionFailed:
		if problem.Code == "capture_required" {
			return exit.New(
				exit.Conflict,
				"use `hep brain capture --stdin --compare` for shared decisions and learnings",
			)
		}

		if problem.Code == "dream_conflict" {
			return exit.New(exit.Conflict, "Brain dream state changed; inspect the current policy and run history")
		}

		if problem.Code == "invalid_proposal_state" {
			return exit.New(exit.Conflict, "the Brain proposal cannot be changed in its current state")
		}

		if problem.Code == "stale_revision" {
			return exit.New(exit.Conflict, "the Brain entry changed since you read it, and nothing was saved; "+
				"read it again before you try again")
		}

		return exit.New(exit.Conflict, "Brain refused a conflicting vault change")
	case http.StatusPreconditionRequired:
		if problem.Code != "revision_required" {
			return exit.New(exit.Failure, "Brain could not complete the request")
		}

		return exit.New(exit.Conflict, "Brain needs to know which revision you read before changing that entry, "+
			"and nothing was saved; read it again first")
	case http.StatusUnprocessableEntity:
		switch {
		case problem.Code == "evidence_required" && len(problem.Fields) == 0:
			// Mandatory guidance changed directly from outside the Brain
			// console, with any sign-in (brains#103): Brain takes that only as
			// a proposal with evidence, and names no field.
			return exit.New(exit.Usage, "Brain takes changes to mandatory guidance from outside the Brain console "+
				"only as a proposal with evidence, and nothing was saved; use `hep brain propose --stdin`, or "+
				"change it in the Brain console")
		case problem.Code == "evidence_required" || problem.Code == "invalid_evidence":
			// Evidence missing or refused in a field, such as a capture or a
			// proposal sent through `hep brain api`.
			return errBrainEvidence(problem)
		}

		if problem.Code == "idempotency_key_reused" {
			return exit.New(exit.Conflict, "Brain already used this idempotency key for a different request")
		}

		return exit.New(exit.Usage, "Brain refused the Markdown document; check its frontmatter and path"+
			brainNamedFields(problem))
	case http.StatusBadRequest, http.StatusUnsupportedMediaType:
		return exit.New(exit.Usage, "Brain refused the vault path or Markdown document; check the path and "+
			"frontmatter"+brainNamedFields(problem))
	case http.StatusRequestEntityTooLarge:
		return exit.New(exit.Usage, "Brain Markdown exceeds the 1 MiB request limit")
	default:
		return exit.New(exit.Failure, "Brain could not complete the request")
	}
}

func brainArgs(minimum, maximum int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) < minimum || len(args) > maximum {
			return exit.New(exit.Usage, "usage: "+cmd.UseLine())
		}

		return nil
	}
}

func brainPathArgs(cmd *cobra.Command, args []string) error {
	directory := cmd.Name() == "ls"
	if directory && len(args) == 0 {
		return nil
	}

	if len(args) != 1 || !brainclient.ValidPath(args[0]) || (!directory && !strings.HasSuffix(args[0], ".md")) {
		return exit.New(exit.Usage, "provide one absolute Brain vault path, such as /me/learnings/note.md")
	}

	if !brainclient.ValidVaultPath(args[0]) {
		return errBrainVaultPath
	}

	return nil
}

func (c *brainCommands) list() *cobra.Command {
	return &cobra.Command{
		Use:   "ls [path]",
		Short: "List a vault directory (default: /me/)",
		Args:  brainPathArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/me/"
			if len(args) == 1 {
				path = strings.TrimSuffix(args[0], "/") + "/"
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			var cursor string

			entries := []brainclient.Entry{}
			seen := make(brainCursors)
			// An entry and its proposed changes share a name; text shows it once.
			shown := make(map[string]bool)
			proposed := 0

			for {
				page, err := brainRequest(cmd.Context(), run, func(token string) (brainclient.Page, error) {
					return run.client.List(cmd.Context(), token, path, cursor)
				})
				if err != nil {
					return err
				}

				if jsonOutput(cmd) {
					entries = append(entries, page.Entries...)
				} else {
					for _, entry := range page.Entries {
						if shown[entry.Name] {
							proposed++

							continue
						}

						shown[entry.Name] = true

						name := terminalText(entry.Name)
						if entry.Type == "directory" {
							name += "/"
						}

						if _, err := fmt.Fprintln(cmd.OutOrStdout(), name); err != nil {
							return err
						}
					}
				}

				cursor = page.NextCursor
				if cursor == "" {
					break
				}

				if err := seen.record(cursor); err != nil {
					return err
				}
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, brainclient.Page{Entries: entries})
			}

			if proposed != 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%d proposed change(s) share a name listed above; --json lists every "+
					"entry.\n", proposed)
			}

			return nil
		},
	}
}

func (r *brainRun) document(ctx context.Context, path string) (brainclient.Document, error) {
	return brainRequest(
		ctx,
		r,
		func(token string) (brainclient.Document, error) { return r.client.Get(ctx, token, path) },
	)
}

func printBrainMarkdownJSON(cmd *cobra.Command, markdown string) error {
	return printJSON(cmd, struct {
		Markdown string `json:"markdown"`
	}{markdown})
}

func (c *brainCommands) cat() *cobra.Command {
	return &cobra.Command{
		Use:   "cat <path>",
		Short: "Print canonical Markdown verbatim or as the markdown field with --json",
		Args:  brainPathArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			doc, err := run.document(cmd.Context(), args[0])
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printBrainMarkdownJSON(cmd, string(doc.Markdown))
			}

			_, err = cmd.OutOrStdout().Write(doc.Markdown)

			return err
		},
	}
}

func (c *brainCommands) edit() *cobra.Command {
	return &cobra.Command{
		Use:   "edit <path>",
		Short: "Edit personal memory or propose a mandatory change to an accepted learning",
		Long: "Open a personal item or accepted learning in $VISUAL or $EDITOR. For ordinary shared changes, " +
			"use `hep brain capture --stdin --compare`. Mandatory proposals need console review.",
		Args: brainPathArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			env := c.env

			editor := first(strings.TrimSpace(env.Source["VISUAL"]), strings.TrimSpace(env.Source["EDITOR"]))
			if editor == "" || env.EditBrain == nil || env.Terminal == nil || !env.Terminal(env.Stdin) ||
				!env.Terminal(env.Stderr) {
				return exit.New(
					exit.Blocked,
					"Brain edit needs a terminal and an explicitly configured VISUAL or EDITOR; use `hep brain write` for stdin",
				)
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			path := args[0]

			doc, err := run.document(cmd.Context(), path)
			if err != nil {
				return err
			}

			if !brainclient.ValidETag(doc.ETag) {
				return brainclient.ErrResponse
			}

			draft, err := c.editDraft(cmd.Context(), editor, doc.Markdown)
			if err != nil {
				return err
			}

			if bytes.Equal(doc.Markdown, draft.data) {
				return errors.Join(printBrainChange(cmd, false, "", "No changes."), draft.discard())
			}

			// The edit names the revision it opened, sent back unchanged. Unless
			// Brain took it, as a revision or a proposal, the draft is kept.
			receipt, err := run.save(cmd, path, draft.data, "", doc.ETag)
			if _, proposal := errors.AsType[*brainclient.ProposalReceipt](err); err != nil && !proposal {
				return draft.kept(err)
			}

			return errors.Join(printBrainSaved(cmd, receipt, err), draft.discard())
		},
	}
}

// editedDraft is a person's edit in its private directory, kept until Brain
// has taken it or nothing changed.
type editedDraft struct {
	data []byte
	dir  string
}

const brainDraftFile = "draft.md"

// kept adds to failure where the draft is: hep never deletes a draft Brain
// hasn't taken.
func (d editedDraft) kept(failure error) error {
	return exit.New(exit.CodeOf(failure), strings.TrimSuffix(failure.Error(), ".")+"; your draft is in "+
		filepath.Join(d.dir, brainDraftFile))
}

func (d editedDraft) discard() error {
	if os.RemoveAll(d.dir) != nil {
		return exit.New(exit.Failure, "could not remove the private Brain edit directory")
	}

	return nil
}

// editDraft opens original in the editor in a private directory. Once the
// editor has run, every failure keeps the directory and says where it is.
func (c *brainCommands) editDraft(ctx context.Context, editor string, original []byte) (editedDraft, error) {
	dir, err := os.MkdirTemp("", "hep-brain-*")
	if err != nil {
		return editedDraft{}, exit.New(exit.Failure, "could not create a private Brain edit directory")
	}

	draft := editedDraft{dir: dir}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return editedDraft{}, errors.Join(exit.New(exit.Failure, "could not open the private Brain edit directory"),
			draft.discard())
	}
	defer root.Close() //nolint:errcheck // Closing the directory handle does not change the draft.

	if err := root.WriteFile(brainDraftFile, original, 0o600); err != nil {
		return editedDraft{}, errors.Join(exit.New(exit.Failure, "could not write the private Brain draft"),
			draft.discard())
	}

	if err := c.env.EditBrain(ctx, editor, filepath.Join(dir, brainDraftFile)); err != nil {
		// Cut off, for example by a closed terminal, or failed after saving:
		// what the person wrote is only there, or in the editor's recovery copy.
		if ctx.Err() != nil {
			return editedDraft{}, draft.kept(exit.New(exit.Interrupted, "nothing was written to Brain"))
		}

		return editedDraft{}, draft.kept(exit.New(exit.Failure,
			"the Brain editor did not complete, and nothing was written to Brain"))
	}

	// Editors may replace the file when saving. Never follow a symlink or
	// block opening a special file in place of the draft.
	file, err := root.OpenFile(brainDraftFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return editedDraft{}, draft.kept(exit.New(exit.Failure, "could not reopen the private Brain draft"))
	}
	defer file.Close() //nolint:errcheck // The read-only file's read errors are checked.

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return editedDraft{}, draft.kept(exit.New(exit.Failure, "the Brain editor did not leave a regular draft file"))
	}

	if draft.data, err = readBrainMarkdown(file); err != nil {
		return editedDraft{}, draft.kept(err)
	}

	return draft, nil
}

func (c *brainCommands) write() *cobra.Command {
	var key, match string

	cmd := &cobra.Command{
		Use:   "write <path>",
		Short: "Write personal Markdown or propose a mandatory change to an accepted learning",
		Long: "Pipe Markdown to write personal memory or propose a mandatory change for console review. " +
			"For shared decisions and learnings, use `hep brain capture --stdin --compare`.",
		Args: brainPathArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("idempotency-key") && !validBrainKey(key) {
				return exit.New(
					exit.Usage,
					"--idempotency-key must have 1 to 255 printable ASCII characters and no spaces",
				)
			}

			if cmd.Flags().Changed("if-match") {
				tag, ok := brainclient.QuotedETag(match)
				if !ok {
					return errBrainIfMatch
				}

				match = tag
			}

			if c.env.Terminal != nil && c.env.Terminal(c.env.Stdin) {
				return exit.New(exit.Usage, "pipe a Markdown document to `hep brain write <path>`")
			}

			doc, err := readBrainMarkdown(c.env.input())
			if err != nil {
				return err
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			receipt, err := run.save(cmd, args[0], doc, key, match)

			return printBrainSaved(cmd, receipt, err)
		},
	}
	cmd.Flags().StringVar(&key, "idempotency-key", "", "Reuse a request key to retry the same write (not a credential)")
	cmd.Flags().StringVar(&match, "if-match", "", "Replace the entry only at the revision you read: its ETag or "+
		"head from hep brain show. Without it, write only creates")

	return cmd
}

func readBrainMarkdown(in io.Reader) ([]byte, error) {
	doc, err := io.ReadAll(io.LimitReader(in, brainclient.MaxDocument+1))
	if err != nil {
		return nil, exit.New(exit.Failure, "could not read Brain Markdown")
	}

	if len(doc) > brainclient.MaxDocument {
		return nil, exit.New(exit.Usage, "Brain Markdown exceeds the 1 MiB request limit")
	}

	return doc, nil
}

func validBrainKey(key string) bool {
	if len(key) == 0 || len(key) > 255 {
		return false
	}

	// Brain takes printable ASCII without spaces.
	for _, c := range key {
		if c <= 0x20 || c > 0x7e {
			return false
		}
	}

	return true
}

// save puts doc at path. A proposal comes back as its *ProposalReceipt error;
// other refusals are explained.
func (r *brainRun) save(cmd *cobra.Command, path string, doc []byte, key, match string) (brainclient.Receipt, error) {
	if key == "" {
		var random [16]byte
		rand.Read(random[:]) // crypto/rand.Read fills the array or terminates the process.
		key = hex.EncodeToString(random[:])
	}

	receipt, err := brainBearerRequest(cmd.Context(), r, func(token string) (brainclient.Receipt, error) {
		return r.client.Put(cmd.Context(), token, path, doc, key, match)
	})
	if _, proposal := errors.AsType[*brainclient.ProposalReceipt](err); err == nil || proposal {
		return receipt, err
	}

	return receipt, brainChangeError(
		err,
		r.profile.Name,
		brainChange{action: "write", target: path, tagged: match != ""},
	)
}

func printBrainSaved(cmd *cobra.Command, receipt brainclient.Receipt, err error) error {
	if proposal, ok := errors.AsType[*brainclient.ProposalReceipt](err); ok {
		return printBrainProposalReceipt(cmd, proposal)
	}

	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, receipt)
	}

	if receipt.LinksRewritten != 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Brain rewrote %d link(s) to stable item IDs.\n", receipt.LinksRewritten)
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Saved Brain revision %d.\n", receipt.Revision)

	return err
}

func printBrainProposalReceipt(cmd *cobra.Command, proposal *brainclient.ProposalReceipt) error {
	var err error

	if jsonOutput(cmd) {
		err = printJSON(cmd, proposal)
	} else {
		_, err = fmt.Fprintf(
			cmd.OutOrStdout(),
			"Brain proposal %s (%s); no live revision written by this request.\n",
			proposal.ID,
			proposal.State,
		)
	}

	if err != nil {
		return err
	}

	switch proposal.State {
	case "accepted":
		return nil
	case "pending":
		return exit.New(exit.Waiting, proposal.Error())
	case "rejected", "withdrawn":
		return exit.New(exit.Rejected, "the Brain proposal was "+proposal.State)
	default:
		return brainclient.ErrResponse
	}
}
