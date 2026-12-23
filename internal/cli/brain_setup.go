package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// BrainHooks replaces the limits of a hepos Brain setup in tests.
type BrainHooks struct {
	// ProjectsWait replaces brainProjectsWait and brainOfferWait.
	ProjectsWait time.Duration
}

const (
	// brainProjectsWait is how long reading the projects may take.
	brainProjectsWait = 20 * time.Second
	// brainOfferWait is brainProjectsWait at the end of an install, which the
	// person did not run for Brain.
	brainOfferWait = 5 * time.Second
	// brainNamedProjects is how many projects an error message names.
	brainNamedProjects = 20
)

var (
	errBrainCancelled = exit.New(exit.OK, "cancelled; Brain was not set up here")
	// errBrainDeclined is a no to the offer, which needs no more words.
	errBrainDeclined = exit.New(exit.OK, "Brain was not set up here")
	// errBrainNever is a no to this and every later offer in the repository.
	errBrainNever = exit.New(exit.OK, "Brain is not wanted here")
)

// brainUnsynced is a setup that wrote its files but could not sync.
type brainUnsynced struct{ message string }

func (e *brainUnsynced) Error() string { return e.message }

// offerBrain offers, in a terminal and inside a Git checkout without
// .brain.yaml, to set up hepos Brain there. Elsewhere it does nothing. A
// Brain failure is reported, not returned: the install itself is done.
func offerBrain(env *Env, cmd *cobra.Command, envName string) {
	if env.Terminal == nil || !env.Terminal(env.Stdin) {
		return
	}

	checkout, err := openBrainCheckout(env)
	if err != nil {
		return
	}

	_, statErr := checkout.root.Lstat(brainConfigName)
	checkout.root.Close() //nolint:errcheck,gosec // Only read.

	if statErr == nil {
		return
	}

	w := cmd.ErrOrStderr()
	fmt.Fprintln(w)

	brain := &brainCommands{env: env, envName: envName}
	err = brain.setUp(cmd, true)
	_, unsynced := errors.AsType[*brainUnsynced](err)

	if errors.Is(err, errBrainPublic) {
		err = brain.offerOptOut(cmd.Context(), w)
	}

	_, stillOn := errors.AsType[*brainStillOn](err)

	switch {
	case err == nil, errors.Is(err, errBrainDeclined):
	case errors.Is(err, errBrainVisibility):
		fmt.Fprintf(
			w,
			"hep: Brain is not offered here: could not confirm that this repository is private. To try again, "+
				"run `hep brain init --env %s` here\n",
			brain.environment(cmd),
		)
	case unsynced, exit.CodeOf(err) == exit.OK:
		fmt.Fprintln(w, "hep:", err)
	case cmd.Context().Err() != nil:
		// An interrupted run is reported once, by Execute.
	case stillOn:
		fmt.Fprintln(w, "hep: Brain was not turned off here:", err)
	default:
		fmt.Fprintf(w, "hep: Brain was not set up: %s. Then run `hep brain init --env %s` here, or leave "+
			"Brain out with --no-brain\n", err,
			brain.environment(cmd))
	}
}

// offerOptOut advises turning Brain off in a public repository and, on a yes,
// does it.
func (c *brainCommands) offerOptOut(ctx context.Context, w io.Writer) error {
	checkout, err := openBrainCheckout(c.env)
	if err != nil {
		return &brainStillOn{err.Error()}
	}
	defer checkout.root.Close() //nolint:errcheck // The write is checked separately.

	yes, err := c.env.confirm(
		ctx,
		w,
		terminalText(checkout.root.Name())+" is a public repository, so the advice is to "+
			"turn Brain off there. Do you want hep to do it for you, in "+brainConfigName+"?",
	)
	if err != nil {
		return err
	}

	if !yes {
		return errBrainDeclined
	}

	return checkout.optOut()
}

// environment is the name of the environment cmd works in.
func (c *brainCommands) environment(cmd *cobra.Command) string {
	profile, err := lookupProfile(c.env, cmd, c.envName)
	if err != nil {
		return c.envName
	}

	return profile.Name
}

// setUp asks for this checkout's project and scopes, writes them and syncs.
// With offer it first asks whether to set Brain up at all.
func (c *brainCommands) setUp(cmd *cobra.Command, offer bool) error {
	written, err := c.initCheckout(cmd, "", &brainQuestions{c: c, cmd: cmd, w: cmd.ErrOrStderr(), offer: offer})
	if err != nil {
		return err
	}

	if err = c.syncCheckout(cmd, brainSyncOptions{}); err != nil {
		return exit.With(exit.CodeOf(err), &brainUnsynced{"wrote " + strings.Join(written, ", ") +
			", but not the Brain instructions: " + err.Error() + ". To finish, run `hep brain sync --env " +
			c.environment(cmd) + "` here"})
	}

	return nil
}

// brainQuestions are what a setup in a terminal asks, on w.
type brainQuestions struct {
	c   *brainCommands
	cmd *cobra.Command
	w   io.Writer
	// personal is the checkout's personal selection file before the questions.
	personal brainCheckoutFile
	offer    bool
}

// checkPersonal refuses personal settings no sync of project can use, and
// returns where they send personal guidance.
func (q *brainQuestions) checkPersonal(checkout *brainCheckoutFS, project string) (brainPersonalOutput, error) {
	request := brainclient.RenderRequest{Project: project}
	output, _, err := q.c.applyPersonal(
		checkout,
		&request,
		brainOutputs{Agents: brainAgentsFile, Rules: brainRulesPath},
	)

	return output, q.unusable(err)
}

// checkRendered refuses a personal output that a document Brain renders for
// these shared scopes would share. Only a path of the person's own can.
func (q *brainQuestions) checkRendered(
	run *brainRun,
	output brainPersonalOutput,
	project string,
	scopes []string,
) error {
	if output.source == "" {
		return nil
	}

	request := brainclient.RenderRequest{Project: project, Mode: "committed"}
	for _, scope := range scopes {
		request.Selection.Include = append(request.Selection.Include, brainclient.Selector{Scope: scope})
	}

	rendered, err := renderBrain(q.cmd.Context(), run, request)
	if err != nil {
		return brainSyncServiceError(err, false)
	}

	return q.unusable(output.apart(rendered.Files))
}

// unusable adds to the refusal of a settings file what to do about it. The
// install's offer says itself how to run the setup again.
func (q *brainQuestions) unusable(err error) error {
	if exit.CodeOf(err) != exit.Usage {
		return err
	}

	next := "; edit or remove it"
	if !q.offer {
		next += ", then run `hep brain init --env " + q.c.environment(q.cmd) + "` again"
	}

	return exit.New(exit.Usage, err.Error()+next)
}

// accept asks whether to set Brain up at all: not now, unless the person says
// yes or never.
func (q *brainQuestions) accept(title string) error {
	picked, err := q.c.env.pick(q.cmd.Context(), q.w, &multiSelect{
		title: title, noun: "answer", one: true, cancelled: errBrainDeclined,
		choices: []choice{
			{label: "Yes"},
			{label: "Not now", ticked: true},
			{
				label: "Never in this repository",
				note:  "Writes " + brainConfigName + " with `enabled: false`, to commit",
			},
		},
	})
	if err != nil {
		return err
	}

	return []error{nil, errBrainDeclined, errBrainNever}[picked[0]]
}

// project asks which of the projects the person can read the checkout at root
// is. names are the checkout's own names: a project with one is preselected.
func (q *brainQuestions) project(run *brainRun, root string, names []brainSlug) (string, error) {
	ctx := q.cmd.Context()
	console := run.profile.BrainConsole + "/brain/org"
	initCommand := "`hep brain init --env " + run.profile.Name + "`"

	wait := brainProjectsWait
	if q.offer {
		wait = brainOfferWait
	}

	// Naming the workspace takes what is left of the wait.
	reading, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	projects, err := q.c.projects(ctx, run, wait)
	if err != nil {
		return "", err
	}

	place := q.c.place(reading, run)

	if err = ctx.Err(); err != nil {
		return "", err
	}

	if len(projects) == 0 {
		return "", exit.New(exit.NotFound, "you can read no Brain project in "+place+"; create one at "+console+
			" or ask a workspace admin for access")
	}

	if q.personal.exists {
		fmt.Fprintln(q.w, "hep keeps your "+brainLocalConfig+" as it is; your personal scopes come from it.")
	}

	if q.offer {
		if err = q.accept("Initialize hep brain in " + terminalText(root) + " with " + place + "?"); err != nil {
			return "", err
		}
	}

	s := &multiSelect{
		title: "Which Brain project is " + terminalText(root) + "? (" + place + ")", noun: "project", one: true,
		cancelled: errBrainCancelled, choices: make([]choice, 0, len(projects)+2),
	}

	// The repository's own names first, best first.
	for _, name := range names {
		if i := slices.Index(projects, name.slug); i >= 0 {
			s.choices = append(s.choices, choice{label: name.slug, state: name.source, ticked: len(s.choices) == 0})
			projects = slices.Delete(projects, i, i+1)
		}
	}

	for _, slug := range projects {
		s.choices = append(s.choices, choice{label: slug})
	}

	create := len(s.choices)
	s.choices = append(s.choices, choice{label: "Create a project in the console"}, choice{label: "Skip for now"})

	picked, err := q.c.env.pick(ctx, q.w, s)
	if err != nil {
		return "", err
	}

	switch at := picked[0]; {
	case at < create:
		return s.choices[at].label, nil
	case at == create:
		fmt.Fprintf(q.w, "To create a Brain project, open\n  %s\nand choose New scope (workspace owners and admins "+
			"can).\n", console)

		if q.c.env.openPage(ctx, console) {
			fmt.Fprintln(q.w, "hep opened that page in your browser.")
		}

		return "", exit.New(exit.OK, "Brain is not set up here yet; once the project exists, run "+initCommand)
	default:
		return "", exit.New(exit.OK, "skipped; to set up Brain here later, run "+initCommand)
	}
}

// scopes is the multi-select of the scopes Brain offers for the project.
// Only the project and the company are shared in .brain.yaml; the others
// resolve from the person's own sign-in (their division, team or self), so
// they go to the gitignored personal file. Every one starts ticked.
func (q *brainQuestions) scopes(offered []string) ([]string, error) {
	if len(offered) == 0 {
		return nil, exit.New(exit.NotFound, "Brain offers no scopes for this checkout")
	}

	title := "Include these Brain scopes (personal ones only in your gitignored .brain.local.yaml):"
	if q.personal.exists {
		title = "Include these Brain scopes (personal ones come from your .brain.local.yaml):"
	}

	s := &multiSelect{
		title:     title,
		noun:      "scope",
		choices:   make([]choice, len(offered)),
		cancelled: errBrainCancelled,
	}
	for i, scope := range offered {
		s.choices[i] = choice{label: scope, ticked: true}
	}

	picked, err := q.c.env.pick(q.cmd.Context(), q.w, s)
	if err != nil {
		return nil, err
	}

	return pickedOf(offered, picked), nil
}

// place names the workspace and environment of run for a question.
func (c *brainCommands) place(ctx context.Context, run *brainRun) string {
	ctx, cancel := context.WithTimeout(ctx, workspaceNameWait)
	defer cancel()

	var id, name string

	if run.session != nil {
		id, name = run.session.Workspace, run.session.WorkspaceName
	} else if actual, err := brainBearerRequest(ctx, run, func(token string) (string, error) {
		return run.client.Workspace(ctx, token)
	}); err == nil {
		id = actual
	}

	if name == "" && id != "" && run.service != nil {
		if directory, err := newWorkspaceDirectory(c.env, run.service, run.profile); err == nil {
			directory.once = true
			name = directory.nameOf(ctx, id)
		}
	}

	workspace := "your workspace"
	if name = first(gateway.Clean(name, maxWorkspaceText), id); name != "" {
		workspace = "workspace " + terminalText(name)
	}

	return workspace + ", " + run.profile.Name
}

// projects are the slugs of the Brain projects the credential of run can
// read, sorted, unless reading them takes longer than wait. What is not a slug is left out: no checkout can select it.
func (c *brainCommands) projects(ctx context.Context, run *brainRun, wait time.Duration) ([]string, error) {
	if hooks := c.env.Brain; hooks != nil && hooks.ProjectsWait > 0 {
		wait = hooks.ProjectsWait
	}

	reading, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	entries, err := brainPages(reading, run, "/v1/scopes", "scopes")

	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil && reading.Err() != nil:
		return nil, exit.New(exit.Failure, "Brain did not answer in time; try again later")
	case exit.CodeOf(err) == exit.Failure:
		return nil, exit.New(exit.Failure, "could not read your Brain projects ("+err.Error()+"); try again later")
	case err != nil:
		return nil, err
	}

	var projects []string

	for _, entry := range entries {
		var scope brainScope
		if sonic.Unmarshal(entry, &scope) != nil {
			return nil, brainclient.ErrResponse
		}

		if slug, ok := strings.CutPrefix(scope.Path, "/projects/"); ok && brainclient.ValidProjectSlug(slug) {
			projects = append(projects, slug)
		}
	}

	slices.Sort(projects)

	return slices.Compact(projects), nil
}

// resolveProject is the first of names Brain has as a project, with its scope
// chain. given is whether the person named it with --project.
func (c *brainCommands) resolveProject(
	ctx context.Context,
	run *brainRun,
	names []brainSlug,
	given bool,
) (project string, chain []string, err error) {
	for _, name := range names {
		chain, err = brainBearerRequest(ctx, run, func(token string) ([]string, error) {
			return run.client.ResolveChain(ctx, token, name.slug)
		})

		if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status == http.StatusNotFound {
			continue
		}

		if err != nil {
			return "", nil, brainSyncServiceError(err, false)
		}

		return name.slug, chain, nil
	}

	return "", nil, c.unknownProject(ctx, run, names, given)
}

// unknownProject says that none of names is a project, and which ones the
// person can choose.
func (c *brainCommands) unknownProject(ctx context.Context, run *brainRun, names []brainSlug, given bool) error {
	failure := &apiFailure{code: exit.NotFound, problem: "project_not_found"}

	switch {
	case given:
		// The value is not echoed: it may be something pasted in the wrong place.
		failure.message = "Brain has no project of that name you can read"
	case len(names) == 0:
		failure.code, failure.problem = exit.Usage, "project_required"
		failure.message = "cannot tell which Brain project this repository is"
	default:
		slugs := make([]string, len(names))
		for i, name := range names {
			slugs[i] = name.slug
		}

		failure.message = "Brain has no project " + strings.Join(slugs, " or ") + " you can read"
	}

	projects, err := c.projects(ctx, run, brainProjectsWait)

	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case exit.CodeOf(err) == exit.Auth:
		return err
	case err != nil:
		// The refusal stands without the list.
	case len(projects) == 0:
		failure.message += "; you can read none: create one at " + run.profile.BrainConsole + "/brain/org or ask a " +
			"workspace admin for access"
	default:
		failure.facts.Items = projects
		named := projects[:min(len(projects), brainNamedProjects)]
		failure.message += "; you can read " + strings.Join(named, ", ")

		if more := len(projects) - len(named); more > 0 {
			failure.message += fmt.Sprintf(" and %d more", more)
		}
	}

	failure.message += "; run `hep brain init --project <slug> --env " + run.profile.Name + "`"

	return failure
}
