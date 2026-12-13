package cli

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/brains/client"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

var errBrainProject = exit.New(
	exit.Usage,
	"provide a project slug such as accounts (1–63 lowercase letters, digits or hyphens; no leading hyphen)",
)

func (c *brainCommands) projectAdmin() *cobra.Command {
	var (
		revision    int64
		acknowledge bool
	)

	group := brainGroup("project", "Manage Brain publication for a project")
	allow := &cobra.Command{
		Use:   "export-allow <project> <item-id>",
		Short: "Approve one exact revision for all readers of any checkout using this project",
		Args:  brainArgs(2, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if revision < 1 || !acknowledge {
				return exit.New(
					exit.Usage,
					"provide a positive --revision and --acknowledge-publication to publish it to all readers "+
						"of any checkout using this project",
				)
			}

			body, err := sonic.Marshal(struct {
				Revision    int64 `json:"revision"`
				Acknowledge bool  `json:"acknowledge_publication"`
			}{revision, acknowledge})
			if err != nil {
				return err
			}

			return c.changeProjectExport(cmd, args[0], args[1], http.MethodPut, body)
		},
	}
	allow.Flags().Int64Var(&revision, "revision", 0, "Exact item revision to publish")
	allow.Flags().BoolVar(
		&acknowledge,
		"acknowledge-publication",
		false,
		"Allow all readers of any checkout using this project to see this revision",
	)
	group.AddCommand(allow, &cobra.Command{
		Use:   "export-revoke <project> <item-id>",
		Short: "Remove approval from the project's next render",
		Args:  brainArgs(2, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.changeProjectExport(cmd, args[0], args[1], http.MethodDelete, nil)
		},
	})

	return group
}

func (c *brainCommands) changeProjectExport(cmd *cobra.Command, project, id, method string, body []byte) error {
	if err := brainProjectTarget(project, id); err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if _, err := run.jsonRequest(cmd, method, "/v1/projects/"+project+"/exports/"+id, body); err != nil {
		return err
	}

	if method == http.MethodPut {
		return printBrainChange(cmd, true, "Brain export approved for this revision.", "")
	}

	return printBrainChange(cmd, true, "Brain export approval revoked.", "")
}

func brainProjectTarget(project, id string) error {
	if !brainclient.ValidProjectSlug(project) {
		return errBrainProject
	}

	if !brainclient.ValidID(id) || id != strings.ToLower(id) {
		return exit.New(exit.Usage, "provide a canonical lowercase UUID")
	}

	return nil
}

func (c *brainCommands) renderCredentials() *cobra.Command {
	var (
		project string
		ttl     time.Duration
	)

	group := brainGroup("render-credential", "Manage project-bound Brain freshness credentials")
	group.PersistentFlags().StringVar(&project, "project", "", "Brain project slug (required)")

	issue := &cobra.Command{
		Use:   "issue --project <slug> --expires-in <duration>",
		Short: "Issue a render-only credential for the project",
		Long: "Issue a render-only credential. The token is returned only once, on non-terminal stdout. " +
			"Pipe it to GitHub Actions secret HEP_BRAIN_RENDER_TOKEN. Use --json to include the credential ID and expiry.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.issueRenderCredential(cmd, project, ttl)
		},
	}
	issue.Flags().DurationVar(&ttl, "expires-in", 0, "Credential lifetime, for example 24h (required; at most 720h)")
	group.AddCommand(issue, &cobra.Command{
		Use:   "revoke --project <slug> <credential-id>",
		Short: "Revoke a project's render credential",
		Args:  brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.revokeRenderCredential(cmd, project, args[0])
		},
	})

	return group
}

func (c *brainCommands) issueRenderCredential(cmd *cobra.Command, project string, ttl time.Duration) error {
	if !brainclient.ValidProjectSlug(project) {
		return errBrainProject
	}

	if ttl <= 0 || ttl > 30*24*time.Hour {
		return exit.New(exit.Usage, "--expires-in must be positive and at most 720h")
	}

	if c.env.Terminal != nil && c.env.Terminal(cmd.OutOrStdout()) {
		return exit.New(
			exit.Blocked,
			"pipe the Brain render credential to the GitHub Actions secret; it is never printed to a terminal",
		)
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	now := time.Now
	if hooks := c.env.Gateway; hooks != nil && hooks.Now != nil {
		now = hooks.Now
	}

	expiresAt := now().UTC().Add(ttl)
	ctx := cmd.Context()

	issued, err := brainRequest(ctx, run, func(token string) (brainclient.RenderCredential, error) {
		return run.client.IssueRenderCredential(ctx, token, project, expiresAt)
	})
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		err = printJSON(cmd, issued)
	} else {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), issued.Token)
	}

	if err != nil {
		// A caller-supplied writer may include the bytes it could not write in its error.
		return exit.New(exit.Failure, "could not write the newly issued Brain credential to stdout")
	}

	if !jsonOutput(cmd) {
		// The token was already delivered; failure to write the metadata is not an issuance failure.
		fmt.Fprintf(
			cmd.ErrOrStderr(),
			"Brain render credential ID: %s (expires %s)\n",
			issued.ID,
			issued.ExpiresAt.UTC().Format(time.RFC3339),
		)
	}

	return nil
}

func (c *brainCommands) revokeRenderCredential(cmd *cobra.Command, project, id string) error {
	if err := brainProjectTarget(project, id); err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	if _, err := brainRequest(ctx, run, func(token string) (struct{}, error) {
		return struct{}{}, run.client.RevokeRenderCredential(ctx, token, project, id)
	}); err != nil {
		return err
	}

	return printBrainChange(cmd, true, "Brain render credential revoked.", "")
}
