package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	brainclient "github.com/hepdevorg/brains/client"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainRenderVariable = "HEP_BRAIN_RENDER_TOKEN"

func (c *brainCommands) init() *cobra.Command {
	var repo string

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create a repository Brain selection and ignore personal outputs",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.initCheckout(cmd, repo)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "GitHub owner/name or repository ID (default: origin)")

	return cmd
}

func (c *brainCommands) sync() *cobra.Command {
	var opts brainSyncOptions

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Render repository Brain instructions",
		Long: "Render committed Brain instructions and a separate gitignored personal file. " +
			"Use --check to verify committed files with no writes or personal configuration. " +
			"Use `hep login` for sync; scoped API keys cannot render. " +
			"A repository-bound HEP_BRAIN_RENDER_TOKEN is used only by --check.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.syncCheckout(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.repo, "repo", "", "GitHub owner/name or repository ID (default: origin)")
	cmd.Flags().BoolVar(&opts.check, "check", false, "Verify committed instructions; exit 4 if out of date")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Report changes without writing any files")

	return cmd
}

func brainRepoFlag(cmd *cobra.Command, repo string) error {
	if cmd.Flags().Changed("repo") && repo == "" {
		return exit.New(exit.Usage, "--repo must be a GitHub owner/name or a positive repository ID")
	}

	return nil
}

func (c *brainCommands) initCheckout(cmd *cobra.Command, repo string) error {
	if err := brainRepoFlag(cmd, repo); err != nil {
		return err
	}

	checkout, err := openBrainCheckout(c.env)
	if err != nil {
		return err
	}
	defer checkout.root.Close() //nolint:errcheck // The result of checkout writes is checked separately.

	if _, err := checkout.root.Lstat(brainConfigName); err == nil {
		return exit.New(exit.Conflict, "`.brain.yaml` already exists; keep or edit it before running `hep brain sync`")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return errBrainRead
	}

	ignore, err := checkout.read(".gitignore")
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	repo, err = checkout.repository(ctx, c.env, repo, false)
	if err != nil {
		return err
	}

	tracked, err := checkout.git(ctx, c.env, "ls-files", "--cached", "-z", "--", brainLocalConfig, brainLocalFile)
	if err != nil {
		return exit.New(exit.Failure, "could not check whether the Brain personal files are already tracked")
	}

	if len(tracked) != 0 {
		return exit.New(exit.Usage, "untrack the Brain personal files before running `hep brain init`")
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	chain, err := brainBearerRequest(ctx, run, func(token string) ([]string, error) {
		return run.client.ResolveChain(ctx, token, repo)
	})
	if err != nil {
		return brainSyncServiceError(err, false)
	}

	starter, err := brainStarter(chain)
	if err != nil {
		return brainSyncServiceError(err, false)
	}

	// Ignore private output before publishing the new selection file.
	if err := addBrainIgnores(checkout, ignore); err != nil {
		return err
	}

	if err := checkout.write(brainConfigName, starter, 0o644, true); err != nil {
		return err
	}

	return printBrainChange(cmd, true, "Created .brain.yaml. Run `hep brain sync` to render instructions.", "")
}

func brainStarter(chain []string) ([]byte, error) {
	cfg := brainConfig{Version: 1}
	seen := make(map[string]struct{}, len(chain))

	for _, scope := range chain {
		if scope == "/me" || strings.HasPrefix(scope, "/people/") {
			continue
		}

		if !brainScopePath(scope, false) {
			return nil, brainclient.ErrResponse
		}

		if _, exists := seen[scope]; !exists {
			cfg.Include = append(cfg.Include, brainclient.Selector{Scope: scope})
			seen[scope] = struct{}{}
		}
	}

	body, err := yaml.Marshal(&cfg)
	if err != nil {
		return nil, brainclient.ErrResponse
	}

	return body, nil
}

func addBrainIgnores(checkout *brainCheckoutFS, current brainCheckoutFile) error {
	const rules = "/" + brainLocalConfig + "\n/" + brainLocalFile + "\n"

	if bytes.HasSuffix(current.bytes, []byte(rules)) {
		return nil
	}

	mode := fs.FileMode(0o644)
	if current.exists {
		mode = current.mode
	}

	body := current.bytes
	if len(body) > 0 && body[len(body)-1] != '\n' {
		body = append(body, '\n')
	}

	body = append(body, rules...)

	return checkout.write(".gitignore", body, mode, false)
}

type brainSyncOptions struct {
	repo   string
	check  bool
	dryRun bool
}

type brainSyncInput struct {
	cfg    brainConfig
	agents brainCheckoutFile
	rules  map[string]struct{}
}

func (c *brainCommands) syncCheckout(cmd *cobra.Command, opts brainSyncOptions) error {
	if err := brainRepoFlag(cmd, opts.repo); err != nil {
		return err
	}

	checkout, err := openBrainCheckout(c.env)
	if err != nil {
		return err
	}
	defer checkout.root.Close() //nolint:errcheck // The result of checkout writes is checked separately.

	token, hasToken := c.env.Source[brainRenderVariable]
	renderOnly := opts.check && hasToken

	ctx := cmd.Context()

	repo, err := checkout.repository(ctx, c.env, opts.repo, renderOnly)
	if err != nil {
		return err
	}

	input, err := checkout.syncInput()
	if err != nil {
		return err
	}

	run, err := c.syncRun(cmd, token, renderOnly)
	if err != nil {
		return err
	}

	request := brainclient.RenderRequest{
		Repository: repo, Mode: "committed", Selection: input.cfg.Selection, BudgetLines: input.cfg.BudgetLines,
		Check: opts.check,
	}

	committed, err := renderBrain(ctx, run, request)
	if err != nil {
		return brainSyncServiceError(err, renderOnly)
	}

	retired, err := checkout.retiredChanges(ctx, c.env, &input, opts.check)
	if err != nil {
		return err
	}

	changes, err := checkout.committedChanges(&input, committed, opts.check)
	if err != nil {
		return brainSyncServiceError(err, renderOnly)
	}

	if len(retired) > 0 {
		changes = append(retired, changes...)
	}

	n := len(input.cfg.Exclude)
	c.warnBrainExcludes(cmd, committed.IgnoredExcludes, n, n)

	if opts.check {
		if len(changes) != 0 {
			return exit.New(
				exit.Conflict,
				"Brain instructions are out of date; run `hep brain sync` and commit the managed files",
			)
		}

		return printBrainChange(cmd, false, "", "Brain instructions are up to date.")
	}

	local, err := c.personalChange(cmd, checkout, run, request, &input)
	if err != nil {
		return brainSyncServiceError(err, false)
	}

	if local.path != "" {
		changes = append(changes, local)
	}

	if opts.dryRun {
		return printBrainChange(
			cmd,
			len(changes) != 0,
			"Brain instructions would change; no files were written.",
			"Brain instructions are up to date.",
		)
	}

	if err := checkout.apply(changes); err != nil {
		return err
	}

	return printBrainChange(cmd, len(changes) != 0, "Updated Brain instructions.", "Brain instructions are up to date.")
}

func (c *brainCommands) warnBrainExcludes(
	cmd *cobra.Command,
	ignored []brainclient.IgnoredExclude,
	globalStart, localStart int,
) {
	warn := c.env.warnOnce(cmd.ErrOrStderr())

	for _, exclude := range ignored {
		file, index := brainConfigName, exclude.SelectorIndex
		switch {
		case index >= localStart:
			file, index = brainLocalConfig, index-localStart
		case index >= globalStart:
			file, index = "global brain.yaml", index-globalStart
		}

		reason := "mandatory learning"
		if exclude.Reason == "accepted_decision" {
			reason = "accepted decision"
		}

		warn(fmt.Sprintf("Brain ignored %s exclude[%d]: %s", file, index, reason))
	}
}

func (c *brainCheckoutFS) syncInput() (brainSyncInput, error) {
	cfg, err := brainCommittedConfig(c)
	if err != nil {
		return brainSyncInput{}, err
	}

	agents, err := c.read(cfg.Outputs.Agents)
	if err != nil {
		return brainSyncInput{}, err
	}

	rules, err := c.listRules(cfg.Outputs.Rules, false)
	if err != nil {
		return brainSyncInput{}, err
	}

	return brainSyncInput{cfg: cfg, agents: agents, rules: rules}, nil
}

func (c *brainCheckoutFS) committedChanges(
	input *brainSyncInput,
	committed brainclient.Rendered,
	check bool,
) ([]brainFileChange, error) {
	block, err := brainBlock(committed.ETag, committed.Agents, input.cfg.Outputs.Agents)
	if err != nil {
		return nil, err
	}

	agents, err := planBrainBlock(input.cfg.Outputs.Agents, input.agents, block, 0o644, check)
	if err != nil {
		return nil, err
	}

	changes, err := c.planRules(input.cfg.Outputs.Rules, input.rules, committed.Rules, check)
	if err != nil {
		return nil, err
	}

	if agents.path != "" {
		changes = append(changes, agents)
	}

	return changes, nil
}

func (c *brainCommands) syncRun(cmd *cobra.Command, token string, renderOnly bool) (*brainRun, error) {
	if !renderOnly {
		return c.run(cmd)
	}

	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return nil, exit.New(exit.Auth, "HEP_BRAIN_RENDER_TOKEN must contain a valid render credential")
	}

	profile, err := lookupProfile(c.env, cmd, c.envName)
	if err != nil {
		return nil, err
	}

	return &brainRun{client: brainclient.New(profile.BrainAPI), key: token}, nil
}

func renderBrain(ctx context.Context, run *brainRun, input brainclient.RenderRequest) (brainclient.Rendered, error) {
	return brainBearerRequest(ctx, run, func(token string) (brainclient.Rendered, error) {
		return run.client.Render(ctx, token, input)
	})
}

func (c *brainCommands) personalChange(
	cmd *cobra.Command,
	checkout *brainCheckoutFS,
	run *brainRun,
	request brainclient.RenderRequest,
	input *brainSyncInput,
) (brainFileChange, error) {
	ctx := cmd.Context()
	output := brainLocalFile
	request.Mode = "personal"
	request.CommittedSelection = &input.cfg.Selection

	global, err := c.readGlobalBrainConfig()
	if err != nil {
		return brainFileChange{}, err
	}

	if err := applyBrainPersonal(global.bytes, "personal Brain config", &request.Selection, &output); err != nil {
		return brainFileChange{}, err
	}

	localStart := len(request.Selection.Exclude)

	local, err := checkout.read(brainLocalConfig)
	if err != nil {
		return brainFileChange{}, err
	}

	if err := applyBrainPersonal(local.bytes, brainLocalConfig, &request.Selection, &output); err != nil {
		return brainFileChange{}, err
	}

	if brainPathsOverlap(output, input.cfg.Outputs.Agents) || brainPathsOverlap(output, input.cfg.Outputs.Rules) {
		return brainFileChange{}, brainConfigError(
			"personal Brain config",
			"local output overlaps a committed output",
		)
	}

	file, err := checkout.read(output)
	if err != nil {
		return brainFileChange{}, err
	}

	personal, err := renderBrain(ctx, run, request)
	if err != nil {
		return brainFileChange{}, err
	}

	var block []byte

	if personal.Personal != "" {
		if err := checkout.canWritePersonal(ctx, c.env, output); err != nil {
			return brainFileChange{}, err
		}

		block, err = brainBlock(personal.ETag, personal.Personal, "")
		if err != nil {
			return brainFileChange{}, err
		}
	}

	c.warnBrainExcludes(cmd, personal.IgnoredExcludes, len(input.cfg.Exclude), localStart)

	return planBrainBlock(output, file, block, 0o600, false)
}

func (c *brainCommands) readGlobalBrainConfig() (brainCheckoutFile, error) {
	dir, err := c.env.Source.Dir()
	if err != nil {
		return brainCheckoutFile{}, brainConfigError("personal Brain config", "home directory is not available")
	}

	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return brainCheckoutFile{}, nil
	}

	if err != nil {
		return brainCheckoutFile{}, exit.New(exit.Failure, "could not open the personal Brain configuration directory")
	}

	defer root.Close() //nolint:errcheck // The directory is only used for reads.

	return readBrainCheckoutFile(root, "brain.yaml")
}

func brainSyncServiceError(err error, renderOnly bool) error {
	var problem *brainclient.Problem
	if !errors.As(err, &problem) {
		if errors.Is(err, brainclient.ErrResponse) || errors.Is(err, brainclient.ErrTransport) {
			return exit.With(exit.Failure, err)
		}

		return err
	}

	switch problem.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		if renderOnly {
			return exit.New(exit.Auth, "Brain refused the render credential; check its repository grant")
		}

		return exit.New(
			exit.Auth,
			"Brain refused repository access; check the grant and use `hep login` for this environment without a scoped API key",
		)
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "Brain could not find this repository or its export grant")
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
		return exit.New(exit.Usage, "Brain refused the selection document; check the repository and filters")
	default:
		return exit.New(exit.Failure, "Brain could not render the repository; check that the service is available")
	}
}
