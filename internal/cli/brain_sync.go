package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const brainRenderVariable = "HEP_BRAIN_RENDER_TOKEN"

func (c *brainCommands) init() *cobra.Command {
	var project string

	cmd := &cobra.Command{
		Use:   "init",
		Short: "Select one Brain project and the company for this checkout and ignore personal outputs",
		Args:  noArgs,
		Long: "Select the Brain project this checkout is. In a terminal without --project, hep lists the projects you " +
			"can read, asks which one this is and which scopes to include, then syncs. Elsewhere it takes the project " +
			"named like the checkout or its origin, and writes only the selection.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !cmd.Flags().Changed("project") && c.interactive() && !jsonOutput(cmd) {
				return c.setUp(cmd, false)
			}

			_, err := c.initCheckout(cmd, project, nil)

			return err
		},
	}
	cmd.Flags().StringVar(&project, "project", "", "Brain project slug (default: ask in a terminal, else the checkout "+
		"or origin name)")

	return cmd
}

func (c *brainCommands) sync() *cobra.Command {
	var opts brainSyncOptions

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync approved company and project instructions into this checkout",
		Long: "Render eligible, approved entries from /company and the project selected in .brain.yaml. " +
			"New revisions sync once approved in Brain. Team and private additions go only to a gitignored personal file. " +
			"Use --check to verify committed files with no writes or personal configuration. " +
			"Use `hep login` for sync; scoped API keys cannot render. " +
			"A project-bound HEP_BRAIN_RENDER_TOKEN is used only by --check.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.syncCheckout(cmd, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.check, "check", false, "Verify committed instructions; exit 4 if out of date")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Report changes without writing any files")

	return cmd
}

// initCheckout writes .brain.yaml for project (inferred when the command
// has no --project), including the project and the company, or for what the
// person answers to ask. It returns the files it wrote.
func (c *brainCommands) initCheckout(
	cmd *cobra.Command,
	project string,
	ask *brainQuestions,
) (written []string, err error) {
	checkout, err := openBrainCheckout(c.env)
	if err != nil {
		return nil, err
	}
	defer checkout.root.Close() //nolint:errcheck // The result of checkout writes is checked separately.

	if err = checkout.unselected(); err != nil {
		return nil, err
	}

	given := cmd.Flags().Changed("project")
	if given && !brainclient.ValidProjectSlug(project) {
		return nil, errBrainProject
	}

	if err = c.requirePrivate(cmd.Context(), checkout); err != nil {
		return nil, err
	}

	if ask != nil {
		// Before anything that can take a while.
		fmt.Fprintln(ask.w, "Reading the Brain projects you can use…")

		if ask.personal, err = checkout.read(brainLocalConfig); err != nil {
			return nil, err
		}
	}

	ctx := cmd.Context()
	names := []brainSlug{{slug: project}}

	if !given {
		names = checkout.names(ctx, c.env)
	}

	tracked, err := checkout.git(ctx, c.env, "ls-files", "--cached", "-z", "--", brainLocalConfig, brainLocalFile)
	if err != nil {
		return nil, exit.New(exit.Failure, "could not check whether the Brain personal files are already tracked")
	}

	if len(tracked) != 0 {
		return nil, exit.New(exit.Usage, "untrack the Brain personal files before running `hep brain init`")
	}

	run, err := c.run(cmd)
	if err != nil {
		return nil, err
	}

	if ask != nil {
		project, err = ask.project(run, checkout.root.Name(), names)
		if errors.Is(err, errBrainNever) {
			return nil, checkout.optOut()
		}

		if err != nil {
			return nil, err
		}

		names = []brainSlug{{slug: project}}
	}

	project, chain, err := c.resolveProject(ctx, run, names, given)
	if err != nil {
		return nil, err
	}

	scopes := []string{"/projects/" + project, "/company"}
	shared := func(scope string) bool { return scope == "/projects/"+project || scope == "/company" }

	if ask != nil {
		// Personal settings the sync would refuse are refused before writing.
		output, err := ask.checkPersonal(checkout, project)
		if err != nil {
			return nil, err
		}

		// A kept personal file decides the personal scopes.
		offered := slices.DeleteFunc(slices.Clone(chain), func(scope string) bool {
			return !brainScopePath(scope, project, true) || ask.personal.exists && !shared(scope)
		})

		if scopes, err = ask.scopes(offered); err != nil {
			return nil, err
		}

		if err = ask.checkRendered(
			run,
			output,
			project,
			slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool {
				return !shared(scope)
			}),
		); err != nil {
			return nil, err
		}

		// The questions stayed open for a while: the workspace or the checkout
		// may have changed meanwhile.
		if err = run.unmoved(ctx); err != nil {
			return nil, err
		}

		if err = checkout.unselected(); err != nil {
			return nil, err
		}

		personal, err := checkout.read(brainLocalConfig)
		if err != nil {
			return nil, err
		}

		if personal.exists != ask.personal.exists || !bytes.Equal(personal.bytes, ask.personal.bytes) {
			return nil, errBrainChanged
		}
	}

	committed := slices.DeleteFunc(slices.Clone(scopes), func(scope string) bool { return !shared(scope) })
	personal := slices.DeleteFunc(slices.Clone(scopes), shared)

	starter, err := brainStarter(project, chain, committed)
	if err != nil {
		return nil, brainSyncServiceError(err, false)
	}

	// Ignore private output before publishing the new selection files.
	ignored, err := addBrainIgnores(checkout)
	if err != nil {
		return nil, err
	}

	if ignored {
		written = append(written, brainIgnoreFile)
	}

	// The person's own file, or one an unfinished setup left, stays as it is.
	if len(personal) > 0 && !ask.personal.exists {
		if err = writeBrainPersonal(checkout, personal); err != nil {
			return nil, err
		}

		written = append(written, brainLocalConfig)
	}

	if err = checkout.write(brainConfigName, starter, 0o644, true); err != nil {
		return nil, err
	}

	message := "Created .brain.yaml. Run `hep brain sync` to render instructions."
	if ask != nil {
		message = "Created .brain.yaml for the Brain project " + project + "."
	}

	return append(written, brainConfigName), printBrainChange(cmd, true, message, "")
}

// brainStillOn is an opt-out that could not be written.
type brainStillOn struct{ reason string }

func (e *brainStillOn) Error() string {
	return e.reason + ". To turn Brain off here yourself, commit a " + brainConfigName + " with the lines `version: 1` " +
		"and `enabled: false`"
}

// optOut writes the .brain.yaml that turns Brain off and says so.
func (c *brainCheckoutFS) optOut() error {
	err := c.unselected()
	if errors.Is(err, errBrainOff) {
		return exit.New(exit.OK, "Brain is already off in this repository")
	}

	if err == nil {
		err = c.write(brainConfigName, []byte(brainOptOut), 0o644, true)
	}

	if err != nil {
		return exit.With(exit.CodeOf(err), &brainStillOn{err.Error()})
	}

	return exit.New(
		exit.OK,
		"wrote "+brainConfigName+" with `enabled: false`, which turns Brain off here. Commit it to "+
			"keep Brain off in other branches and clones too",
	)
}

// unselected refuses a checkout that has a .brain.yaml.
func (c *brainCheckoutFS) unselected() error {
	_, err := c.root.Lstat(brainConfigName)

	switch {
	case err == nil:
		if _, err = brainCommittedConfig(c); errors.Is(err, errBrainOff) {
			return err
		}

		return exit.New(exit.Conflict, "`.brain.yaml` already exists; keep or edit it before running `hep brain sync`")
	case !errors.Is(err, fs.ErrNotExist):
		return errBrainRead
	default:
		return nil
	}
}

func brainStarter(project string, chain, scopes []string) ([]byte, error) {
	if !slices.Contains(chain, "/projects/"+project) || !slices.Contains(chain, "/company") {
		return nil, exit.New(exit.Failure, "Brain did not resolve both the selected project and /company")
	}

	cfg := brainConfig{Version: 1, Project: project}
	for _, scope := range scopes {
		cfg.Include = append(cfg.Include, brainclient.Selector{Scope: scope})
	}

	body, err := yaml.Marshal(&cfg)
	if err != nil {
		return nil, brainclient.ErrResponse
	}

	return body, nil
}

// writeBrainPersonal includes scopes from the gitignored personal selection
// file, which must not exist yet.
func writeBrainPersonal(checkout *brainCheckoutFS, scopes []string) error {
	cfg := brainPersonalConfig{Version: 1}

	for _, scope := range scopes {
		cfg.Include = append(cfg.Include, brainclient.Selector{Scope: scope})
	}

	body, err := yaml.Marshal(&cfg)
	if err != nil {
		return brainclient.ErrResponse
	}

	return checkout.write(brainLocalConfig, body, 0o600, true)
}

// addBrainIgnores makes Git ignore the personal files; changed is false when
// it did already.
func addBrainIgnores(checkout *brainCheckoutFS) (changed bool, err error) {
	const rules = "/" + brainLocalConfig + "\n/" + brainLocalFile + "\n"

	current, err := checkout.read(brainIgnoreFile)
	if err != nil || bytes.HasSuffix(current.bytes, []byte(rules)) {
		return false, err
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

	return true, checkout.write(brainIgnoreFile, body, mode, false)
}

type brainSyncOptions struct {
	check  bool
	dryRun bool
}

type brainSyncInput struct {
	cfg    brainConfig
	agents brainCheckoutFile
	rules  map[string]struct{}
	files  []brainclient.Contribution
}

func (c *brainCommands) syncCheckout(cmd *cobra.Command, opts brainSyncOptions) error {
	checkout, err := openBrainCheckout(c.env)
	if err != nil {
		return err
	}
	defer checkout.root.Close() //nolint:errcheck // The result of checkout writes is checked separately.

	token, hasToken := c.env.Source[brainRenderVariable]
	renderOnly := opts.check && hasToken

	ctx := cmd.Context()

	input, err := checkout.syncInput()
	if err != nil {
		return err
	}

	// The repository may have become public since its setup.
	if !opts.check && !opts.dryRun {
		if err = c.requirePrivate(ctx, checkout); err != nil {
			return err
		}
	}

	run, err := c.syncRun(cmd, token, renderOnly)
	if err != nil {
		return err
	}

	request := brainclient.RenderRequest{
		Project:      input.cfg.Project,
		Mode:         "committed",
		Selection:    input.cfg.Selection,
		BudgetTokens: input.cfg.BudgetTokens,
		Check:        opts.check,
	}

	committed, err := renderBrain(ctx, run, request)
	if err != nil {
		return brainSyncServiceError(err, renderOnly)
	}

	changes, err := checkout.committedChanges(ctx, c.env, &input, committed, opts.check)
	if opts.check && (exit.CodeOf(err) == exit.Conflict || err == nil && len(changes) != 0) {
		return exit.New(
			exit.Conflict,
			"Brain instructions are out of date; run `hep brain sync` and commit the managed files",
		)
	}

	if err != nil {
		return brainSyncServiceError(err, renderOnly)
	}

	n := len(input.cfg.Exclude)
	c.warnBrainExcludes(cmd, committed.IgnoredExcludes, n, n)

	if opts.check {
		return printBrainChange(cmd, false, "", "Brain instructions are up to date.")
	}

	local, err := c.personalChange(cmd, checkout, run, request, &input, changes)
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
			file, index = brainGlobalConfig, index-globalStart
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
	ctx context.Context,
	env *Env,
	input *brainSyncInput,
	committed brainclient.Rendered,
	check bool,
) ([]brainFileChange, error) {
	outputs := input.cfg.Outputs
	input.files = committed.Files

	for _, file := range committed.Files {
		if brainPathsOverlap(file.Path, outputs.Agents) || brainPathsOverlap(file.Path, outputs.Rules) {
			return nil, brainConfigError(brainConfigName, "a configured output overlaps a rendered document")
		}
	}

	changes, err := c.retiredChanges(ctx, env, input, check)
	if err != nil {
		return nil, err
	}

	rules, err := c.planRules(outputs, input.rules, committed.Rules, check)
	if err != nil {
		return nil, err
	}

	changes = append(changes, rules...)

	add := func(from, path, owner, body string, current brainCheckoutFile) error {
		content, err := outputs.rebaseLinks(body, from, path)
		if err != nil {
			return err
		}

		block, err := brainBlock(committed.ETag, content, owner+path)
		if err != nil {
			return err
		}

		change, err := planBrainBlock(path, current, block, owner, check)
		if err != nil {
			return err
		}

		if change.path != "" {
			changes = append(changes, change)
		}

		return nil
	}

	if err := add(brainAgentsFile, outputs.Agents, brainAgentsOwner, committed.Agents, input.agents); err != nil {
		return nil, err
	}

	for _, file := range committed.Files {
		if brainclient.IsReferenceAsset(file.Path) {
			continue
		}

		current, err := c.read(file.Path)
		if err != nil {
			return nil, err
		}

		if err := add(file.Path, file.Path, brainFileOwner, file.Content, current); err != nil {
			return nil, err
		}
	}

	assets, err := c.planAssets(committed.Files, check)
	if err != nil {
		return nil, err
	}

	return append(changes, assets...), nil
}

func (c *brainCommands) syncRun(cmd *cobra.Command, token string, renderOnly bool) (*brainRun, error) {
	if !renderOnly {
		return c.run(cmd)
	}

	if workspace, err := c.expectedWorkspace(cmd); err != nil || workspace != "" {
		return nil, cmp.Or(err, exit.New(exit.Usage, "a render credential names no workspace to check; unset "+
			brainRenderVariable+" or leave out --workspace"))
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

// brainPersonalOutput is where personal guidance goes, and the settings file
// that says so ("" for the default).
type brainPersonalOutput struct{ path, source string }

// apart refuses an output that a document of the shared render would share.
func (o brainPersonalOutput) apart(files []brainclient.Contribution) error {
	for _, file := range files {
		if brainPathsOverlap(o.path, file.Path) {
			return brainConfigError(
				first(o.source, "personal Brain config"),
				"local output overlaps a rendered document",
			)
		}
	}

	return nil
}

// applyPersonal adds the person's own settings, the global ones and then the
// checkout's, to request. localStart is the index of the checkout's first
// exclude.
func (c *brainCommands) applyPersonal(
	checkout *brainCheckoutFS,
	request *brainclient.RenderRequest,
	outputs brainOutputs,
) (output brainPersonalOutput, localStart int, err error) {
	output.path = brainLocalFile

	for _, settings := range []struct {
		read func() (brainCheckoutFile, error)
		name string
	}{
		{c.readGlobalBrainConfig, brainGlobalConfig},
		{func() (brainCheckoutFile, error) { return checkout.read(brainLocalConfig) }, brainLocalConfig},
	} {
		localStart = len(request.Selection.Exclude)

		file, err := settings.read()
		if err != nil {
			return output, 0, err
		}

		var path string
		if err = applyBrainPersonal(file.bytes, settings.name, request, &path); err != nil {
			return output, 0, err
		}

		if path != "" {
			output = brainPersonalOutput{path, settings.name}
		}
	}

	if brainPathsOverlap(output.path, outputs.Agents) || brainPathsOverlap(output.path, outputs.Rules) {
		return output, 0, brainConfigError(first(output.source, "personal Brain config"),
			"local output overlaps a committed output")
	}

	return output, localStart, nil
}

func (c *brainCommands) personalChange(
	cmd *cobra.Command,
	checkout *brainCheckoutFS,
	run *brainRun,
	request brainclient.RenderRequest,
	input *brainSyncInput,
	committed []brainFileChange,
) (brainFileChange, error) {
	ctx := cmd.Context()
	request.Mode = "personal"
	request.CommittedSelection = &input.cfg.Selection

	target, localStart, err := c.applyPersonal(checkout, &request, input.cfg.Outputs)
	if err != nil {
		return brainFileChange{}, err
	}

	if err := target.apart(input.files); err != nil {
		return brainFileChange{}, err
	}

	output := target.path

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

	if block, err = c.importAgents(cmd, checkout, personal, output, file, block, committed); err != nil {
		return brainFileChange{}, err
	}

	c.warnBrainExcludes(cmd, personal.IgnoredExcludes, len(input.cfg.Exclude), localStart)

	return planBrainBlock(output, file, block, "", false)
}

// importAgents is the personal block, block without imports, with the imports
// that keep the shared instructions visible to Claude Code. Next to a person's
// own text it can hold nothing else.
func (c *brainCommands) importAgents(
	cmd *cobra.Command,
	checkout *brainCheckoutFS,
	personal brainclient.Rendered,
	output string,
	file brainCheckoutFile,
	block []byte,
	committed []brainFileChange,
) ([]byte, error) {
	imports, err := checkout.hiddenAgents(output, file, block, committed)
	if err != nil || imports == "" {
		return block, err
	}

	if block != nil {
		return brainBlock(personal.ETag, imports+"\n"+personal.Personal, "")
	}

	// The person's own file may be committed: hep then leaves it, and imports it
	// already has, alone. Personal guidance Brain no longer returns still goes.
	err = checkout.canWritePersonal(cmd.Context(), c.env, output)
	if exit.CodeOf(err) == exit.Usage {
		var current []byte
		if start, end, valid := brainBlockSpan(output, file.bytes, ""); valid && start >= 0 &&
			importsOnly(file.bytes[start:end]) {
			current = file.bytes[start:end]
		}

		if imports, err = checkout.hiddenAgents(output, file, current, committed); err != nil || imports == "" {
			return current, err
		}

		c.env.warnOnce(cmd.ErrOrStderr())("Claude Code ignores AGENTS.md because of " + output +
			", which hep leaves alone unless Git ignores it; add a line with " +
			strings.Join(strings.Fields(imports), " and ") + " to it yourself")

		return current, nil
	}

	if err != nil {
		return nil, err
	}

	return brainBlock(personal.ETag, imports, "")
}

// importsOnly reports whether hep's block holds imports and no guidance.
func importsOnly(block []byte) bool {
	for line := range bytes.Lines(block) {
		line = bytes.TrimSpace(line)
		if len(line) > 0 && line[0] != '@' && !bytes.HasPrefix(line, []byte("<!--")) {
			return false
		}
	}

	return true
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

	if problem.Code == "file_taken" {
		return errBrainFileTaken(problem.Files, problem.FilesUnlisted, true)
	}

	switch problem.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		if renderOnly {
			return exit.New(
				exit.Auth,
				"Brain refused the render credential; check that it is valid for the project in .brain.yaml",
			)
		}

		return exit.New(
			exit.Auth,
			"Brain refused project access; check your permissions and use `hep login` without a scoped API key",
		)
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "Brain could not find this project; check the project slug and workspace")
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
		return exit.New(exit.Usage, "Brain refused the selection document; check the project and filters")
	default:
		return exit.New(exit.Failure, "Brain could not render the project; check that the service is available")
	}
}
