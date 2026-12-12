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
	"regexp"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/brains/client"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const brainKeyVariable = "HEP_BRAIN_API_KEY"

var brainRevision = regexp.MustCompile(`^"[1-9][0-9]*"$`)

type brainCommands struct {
	env     *Env
	envName string
}

func brainGroup(use, short string) *cobra.Command {
	return &cobra.Command{
		Use: use, Short: short,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
}

func brainCommand(env *Env) *cobra.Command {
	c := brainCommands{env: env}
	group := brainGroup("brain", "Use the hepos Brain vault and sync repository instructions")
	group.Long = "Read and write the live hepos Brain vault, or sync Brain instructions into a repository. " +
		"Use `hep brain login`, `hep key store brain`, or HEP_BRAIN_API_KEY."
	group.PersistentFlags().StringVar(&c.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	group.AddCommand(
		c.sessionCommand(false),
		c.sessionCommand(true),
		c.list(),
		c.cat(),
		c.edit(),
		c.write(),
		c.scope(),
		c.category(),
		c.show(),
		c.proposals(),
		c.policy(),
		c.retrieve("context", "Assemble effective Brain context", "/v1/context:assemble"),
		c.retrieve("recall", "Recall relevant Brain memory", "/v1/context:assemble"),
		c.retrieve("search", "Search readable Brain memory", "/v1/search"),
		c.lifecycle("promote", "Propose an item at a wider scope"),
		c.lifecycle("retire", "Retire an item without erasing its history"),
		c.lifecycle("restore", "Restore a retired item by stable ID"),
		c.lifecycle("confirm", "Confirm that an item is still true"),
		c.health(),
		c.decision(),
		c.imports(),
		c.exports(),
		c.repositoryAdmin(),
		c.renderCredentials(),
		c.api(),
		c.init(),
		c.sync(),
	)

	return group
}

func (c *brainCommands) sessionCommand(logout bool) *cobra.Command {
	if logout {
		return &cobra.Command{
			Use:   "logout",
			Short: "Sign out of Brain without removing scoped keys",
			RunE: func(cmd *cobra.Command, _ []string) error {
				run, err := newSignInRun(c.env, cmd, c.envName)
				if err != nil {
					return err
				}

				signedIn, err := run.service.SignOut(cmd.Context(), run.profile.ForBrainCLI())
				if err != nil {
					return err
				}

				return printBrainChange(cmd, signedIn, "Signed out of Brain.", "No Brain sign-in to remove.")
			},
		}
	}

	return &cobra.Command{
		Use:   "login",
		Short: "Sign in to Brain in one workspace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newSignInRun(c.env, cmd, c.envName)
			if err != nil {
				return err
			}

			_, err = run.service.SignIn(cmd.Context(), run.profile.ForBrainCLI(), func(code gateway.DeviceCode) {
				fmt.Fprintf(
					cmd.ErrOrStderr(),
					"To sign in to Brain, open\n  %s\nand confirm the code %s. Waiting…\n",
					code.URL,
					code.UserCode,
				)
			})
			if err != nil {
				return err
			}

			return printBrainChange(cmd, true, "Signed in to Brain.", "")
		},
	}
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

	_, err := fmt.Fprintln(cmd.OutOrStdout(), message)

	return err
}

type brainRun struct {
	client  *brainclient.Client
	service *gateway.Service
	profile gateway.Profile
	key     string
	// Pin the sign-in throughout an edit or paginated read, even across token refresh.
	signIn string
}

func (c *brainCommands) run(cmd *cobra.Command) (*brainRun, error) {
	profile, err := lookupProfile(c.env, cmd, c.envName)
	if err != nil {
		return nil, err
	}

	key, found, err := envAPIKey(c.env, brainKeyVariable, profile)
	if err != nil {
		return nil, err
	}

	run := &brainRun{client: brainclient.New(profile.BrainAPI), profile: profile.ForBrainCLI()}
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

	return run, nil
}

func brainRequest[T any](ctx context.Context, run *brainRun, op func(string) (T, error)) (T, error) {
	answer, err := brainBearerRequest(ctx, run, op)

	return answer, brainError(err)
}

func brainBearerRequest[T any](ctx context.Context, run *brainRun, op func(string) (T, error)) (T, error) {
	if run.key != "" {
		return op(run.key)
	}

	var rejected string
	for {
		minted, err := run.service.Mint(ctx, run.profile, gateway.AudienceBrain, run.signIn, rejected)
		if err != nil {
			var zero T

			return zero, err
		}

		run.signIn = minted.Session.ID
		token := minted.Access.Token
		answer, err := op(token)

		var problem *brainclient.Problem
		if rejected != "" || !errors.As(err, &problem) || problem.Status != http.StatusUnauthorized {
			return answer, err
		}

		rejected = token
	}
}

func brainError(err error) error {
	var problem *brainclient.Problem
	if !errors.As(err, &problem) {
		return err
	}

	if problem.Status == http.StatusConflict && problem.Code == "approval_required" {
		reason := ""

		switch problem.Floor {
		case "mandatory":
			reason = " (mandatory enforcement)"
		case "decision_status":
			reason = " (decision status)"
		case "untrusted_origin":
			reason = " (untrusted origin)"
		}

		return exit.New(
			exit.Waiting,
			"Brain requires a person's approval"+reason+"; this operation did not write anything",
		)
	}

	switch problem.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		if problem.Code == "person_token_required" {
			return exit.New(exit.Auth, "Brain needs a person signed in; use `hep brain login` without a scoped key")
		}

		return exit.New(
			exit.Auth,
			"Brain refused access; check your scoped key or run `hep brain login` for this environment",
		)
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "Brain resource not found")
	case http.StatusPreconditionRequired:
		return exit.New(exit.Blocked, "Brain requires a fresh sign-in; run `hep brain login` for this environment")
	case http.StatusConflict, http.StatusPreconditionFailed:
		if problem.Code == "invalid_proposal_state" {
			return exit.New(exit.Conflict, "the Brain proposal cannot be changed in its current state")
		}

		if problem.Code == "stale_revision" {
			return exit.New(
				exit.Conflict,
				"the Brain revision changed; reopen the current revision and reapply your edits",
			)
		}

		return exit.New(exit.Conflict, "Brain refused a conflicting vault change")
	case http.StatusUnprocessableEntity:
		if problem.Code == "invalid_approval_policy" {
			return exit.New(exit.Usage, "Brain refused the approval counts; a scope can only raise the workspace count")
		}

		if problem.Code == "idempotency_key_reused" {
			return exit.New(exit.Conflict, "Brain already used this idempotency key for a different request")
		}

		return exit.New(exit.Usage, "Brain refused the Markdown document; check its frontmatter and path")
	case http.StatusBadRequest, http.StatusUnsupportedMediaType:
		return exit.New(exit.Usage, "Brain refused the vault path or Markdown document; check the path and frontmatter")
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
			seen := make(map[string]struct{})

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

				if _, repeated := seen[cursor]; repeated {
					return brainclient.ErrResponse
				}

				seen[cursor] = struct{}{}
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, brainclient.Page{Entries: entries})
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
		Short: "Open a vault item in $VISUAL or $EDITOR and save if changed",
		Args:  brainPathArgs,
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

			if !brainRevision.MatchString(doc.ETag) {
				return brainclient.ErrResponse
			}

			draft, err := c.editDraft(cmd.Context(), editor, doc.Markdown)
			if err != nil {
				return err
			}

			if bytes.Equal(doc.Markdown, draft) {
				return printBrainChange(cmd, false, "", "No changes.")
			}

			return run.put(cmd, path, draft, "", doc.ETag)
		},
	}
}

func (c *brainCommands) editDraft(ctx context.Context, editor string, original []byte) (_ []byte, err error) {
	dir, err := os.MkdirTemp("", "hep-brain-*")
	if err != nil {
		return nil, exit.New(exit.Failure, "could not create a private Brain edit directory")
	}
	defer func() {
		if os.RemoveAll(dir) != nil {
			err = errors.Join(err, exit.New(exit.Failure, "could not remove the private Brain edit directory"))
		}
	}()

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, exit.New(exit.Failure, "could not open the private Brain edit directory")
	}
	defer root.Close() //nolint:errcheck // Closing the directory handle does not change the draft.

	const draft = "draft.md"
	if err := root.WriteFile(draft, original, 0o600); err != nil {
		return nil, exit.New(exit.Failure, "could not write the private Brain draft")
	}

	if err := c.env.EditBrain(ctx, editor, filepath.Join(dir, draft)); err != nil {
		return nil, exit.New(exit.Failure, "the Brain editor did not complete; nothing was written")
	}

	// Editors may replace the file when saving. Never follow a symlink or
	// block opening a special file in place of the draft.
	file, err := root.OpenFile(draft, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, exit.New(exit.Failure, "could not reopen the private Brain draft")
	}
	defer file.Close() //nolint:errcheck // The read-only file's read errors are checked.

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, exit.New(exit.Failure, "the Brain editor did not leave a regular draft file")
	}

	return readBrainMarkdown(file)
}

func (c *brainCommands) write() *cobra.Command {
	var key, match string

	cmd := &cobra.Command{
		Use:   "write <path>",
		Short: "Create or update a vault item with Markdown from stdin",
		Args:  brainPathArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("idempotency-key") && !validBrainKey(key) {
				return exit.New(
					exit.Usage,
					"--idempotency-key must have 1 to 255 printable ASCII characters without surrounding spaces",
				)
			}

			if cmd.Flags().Changed("if-match") && !brainRevision.MatchString(match) {
				return exit.New(exit.Usage, `--if-match must be a quoted Brain revision ETag, such as '"3"'`)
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

			return run.put(cmd, args[0], doc, key, match)
		},
	}
	cmd.Flags().StringVar(&key, "idempotency-key", "", "Reuse a request key to retry the same write (not a credential)")
	cmd.Flags().StringVar(&match, "if-match", "", "Only update the revision with this quoted ETag")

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
	if len(key) == 0 || len(key) > 255 || strings.TrimSpace(key) != key {
		return false
	}

	for _, c := range key {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}

	return true
}

func (r *brainRun) put(cmd *cobra.Command, path string, doc []byte, key, match string) error {
	if key == "" {
		var random [16]byte
		rand.Read(random[:]) // crypto/rand.Read fills the array or terminates the process.
		key = hex.EncodeToString(random[:])
	}

	receipt, err := brainRequest(cmd.Context(), r, func(token string) (brainclient.Receipt, error) {
		return r.client.Put(cmd.Context(), token, path, doc, key, match)
	})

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
