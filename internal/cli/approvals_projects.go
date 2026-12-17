package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// maxProjectText bounds one project name or slug hep prints.
const maxProjectText = 256

// projectWriters says who can change projects.
const projectWriters = "Changing projects needs a personal key of a workspace owner or admin holding " +
	"approvals.write_projects (" + approvalsKeyVariable + " or one stored with `hep key store approvals`), or " +
	"the console; a `hep login` session cannot change projects."

// projectFlags names the flag behind each field a project_invalid refusal names.
var projectFlags = map[string]string{"name": "--name", "slug": "--slug", "repositories": "--repo"}

func approvalsProjectsCommand(env *Env, envName *string) *cobra.Command {
	command := &cobra.Command{
		Use:   "projects",
		Short: "List and manage the workspace's projects",
		Long: "List the workspace's projects (the default), or create, rename, re-slug, assign repositories to, " +
			"merge and delete them. A project is named by its slug or any of its aliases; a repository " +
			"(github.com/<owner>/<name>) belongs to at most one project, which its proposals follow unless they " +
			"name another. " + projectWriters,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return listProjects(env, cmd, *envName) },
	}

	command.AddCommand(
		approvalsProjectsListCommand(env, envName),
		approvalsProjectsCreateCommand(env, envName),
		approvalsProjectsUpdateCommand(env, envName),
		approvalsProjectsMergeCommand(env, envName),
		approvalsProjectsDeleteCommand(env, envName),
	)

	return command
}

// slugArg reads the one project slug argument; the server resolves aliases.
func slugArg(cmd *cobra.Command, args []string) error {
	if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
		return exit.New(exit.Usage, cmd.CommandPath()+" takes one project slug or alias")
	}

	return nil
}

func approvalsProjectsListCommand(env *Env, envName *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the workspace's projects with their aliases and repositories",
		Args:  noArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return listProjects(env, cmd, *envName) },
	}
}

func listProjects(env *Env, cmd *cobra.Command, envName string) error {
	run, err := newApprovalsRun(env, cmd, envName)
	if err != nil {
		return err
	}

	projects, err := run.client.Projects(cmd.Context())
	if err != nil {
		return projectError(err)
	}

	if jsonOutput(cmd) {
		if projects == nil {
			projects = []hepa.Project{}
		}

		return printJSON(cmd, struct {
			Projects []hepa.Project `json:"projects"`
		}{projects})
	}

	if len(projects) == 0 {
		_, err = fmt.Fprintln(run.out(), "No projects. Create one with `hep approvals projects create --name NAME`.")

		return err
	}

	table := tabwriter.NewWriter(run.out(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "NAME\tSLUG\tALIASES\tREPOSITORIES")

	for _, project := range projects {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", gateway.Clean(project.Name, maxProjectText),
			gateway.Clean(project.Slug, maxProjectText), cleanList(project.Aliases),
			cleanList(project.Repositories))
	}

	return table.Flush()
}

func cleanList(values []string) string {
	if len(values) == 0 {
		return "-"
	}

	cleaned := make([]string, len(values))
	for i, value := range values {
		cleaned[i] = gateway.Clean(value, maxProjectText)
	}

	return strings.Join(cleaned, ", ")
}

func approvalsProjectsCreateCommand(env *Env, envName *string) *cobra.Command {
	var body hepa.NewProject

	command := &cobra.Command{
		Use:   "create --name NAME [--slug SLUG] [--repo REPOSITORY]...",
		Short: "Create a project",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(body.Name) == "" {
				return exit.New(exit.Usage, "--name is required")
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			project, err := run.client.CreateProject(cmd.Context(), body)
			if err != nil {
				return projectError(err)
			}

			return run.printProject(project, "Created")
		},
	}

	command.Flags().StringVar(&body.Name, "name", "", "The project's display name")
	command.Flags().StringVar(&body.Slug, "slug", "", "The project's slug (default: derived from --name)")
	command.Flags().StringArrayVar(&body.Repositories, "repo", nil,
		"A repository (github.com/<owner>/<name>) whose proposals belong to the project; repeatable")

	return command
}

func approvalsProjectsUpdateCommand(env *Env, envName *string) *cobra.Command {
	var (
		name, slug string
		repos      []string
		noRepos    bool
	)

	command := &cobra.Command{
		Use:   "update SLUG [--name NAME] [--slug SLUG] [--repo REPOSITORY]... [--no-repos]",
		Short: "Rename a project, change its slug or replace its repositories",
		Long: "Change the project named by SLUG (its slug or an alias). A new --slug keeps the old one as an " +
			"alias. --repo replaces the project's repositories with the ones given; --no-repos removes them all.",
		Args: slugArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			var change hepa.ProjectChange

			flags := cmd.Flags()
			if flags.Changed("name") {
				change.Name = &name
			}

			if flags.Changed("slug") {
				change.Slug = &slug
			}

			switch {
			case noRepos && len(repos) > 0:
				return exit.New(exit.Usage, "--repo and --no-repos cannot be combined")
			case noRepos:
				change.Repositories = &[]string{}
			case len(repos) > 0:
				change.Repositories = &repos
			}

			if change == (hepa.ProjectChange{}) {
				return exit.New(exit.Usage, "nothing to change: give --name, --slug, --repo or --no-repos")
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			project, err := run.client.UpdateProject(cmd.Context(), args[0], change)
			if err != nil {
				return projectError(err)
			}

			return run.printProject(project, "Updated")
		},
	}

	command.Flags().StringVar(&name, "name", "", "A new display name")
	command.Flags().StringVar(&slug, "slug", "", "A new slug; the current one becomes an alias")
	command.Flags().StringArrayVar(&repos, "repo", nil,
		"Replace the project's repositories with these (github.com/<owner>/<name>); repeatable")
	command.Flags().BoolVar(&noRepos, "no-repos", false, "Remove every repository from the project")

	return command
}

func approvalsProjectsMergeCommand(env *Env, envName *string) *cobra.Command {
	var into string

	command := &cobra.Command{
		Use:   "merge SLUG --into SLUG",
		Short: "Merge a project into another",
		Long: "Move the proposals and repositories of the project named by SLUG to the --into project; every " +
			"slug of the merged project becomes an alias of the target, and the merged project is gone.",
		Args: slugArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(into) == "" {
				return exit.New(exit.Usage, "--into names the project to merge into")
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			project, err := run.client.MergeProject(cmd.Context(), args[0], into)
			if err != nil {
				return projectError(err)
			}

			return run.printProject(project, "Merged "+gateway.Clean(args[0], maxProjectText)+" into")
		},
	}

	command.Flags().StringVar(&into, "into", "", "The slug or alias of the project to merge into")

	return command
}

func approvalsProjectsDeleteCommand(env *Env, envName *string) *cobra.Command {
	var yes bool

	command := &cobra.Command{
		Use:   "delete SLUG [--yes]",
		Short: "Delete a project",
		Long: "Delete the project named by SLUG. Its proposals follow their repository's project again, its " +
			"repositories lose their project, and its slugs stay reserved. Asks for confirmation unless --yes.",
		Args: slugArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			slug := args[0]

			if !yes {
				if env.Terminal == nil || !env.Terminal(env.Stdin) {
					return exit.New(exit.Usage, "deleting a project needs confirmation: pass --yes")
				}

				fmt.Fprintf(cmd.ErrOrStderr(), "Delete project %s? Its slugs stay reserved. [y/N] ",
					gateway.Clean(slug, maxProjectText))

				line, err := env.readLine()
				if err != nil && !errors.Is(err, io.EOF) {
					return err
				}

				if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
					return exit.New(exit.OK, "cancelled; nothing was deleted")
				}
			}

			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			if err = run.client.DeleteProject(cmd.Context(), slug); err != nil {
				return projectError(err)
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, struct {
					Deleted string `json:"deleted"`
				}{slug})
			}

			_, err = fmt.Fprintf(run.out(), "Deleted project %s\n", gateway.Clean(slug, maxProjectText))

			return err
		},
	}

	command.Flags().BoolVar(&yes, "yes", false, "Delete without asking for confirmation")

	return command
}

func (r *approvalsRun) printProject(project hepa.Project, verb string) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, project)
	}

	_, err := fmt.Fprintf(r.out(), "%s project %s (%s)\n  aliases: %s\n  repositories: %s\n", verb,
		gateway.Clean(project.Name, maxProjectText), gateway.Clean(project.Slug, maxProjectText),
		cleanList(project.Aliases), cleanList(project.Repositories))

	return err
}

// projectError explains the project refusals; the exit code is apiError's.
func projectError(err error) error {
	problem, ok := errors.AsType[*hepa.Problem](err)
	if !ok {
		return apiError(err)
	}

	var message string

	detail := gateway.Clean(problem.Detail, maxText)

	switch problem.Code {
	case hepa.ProjectNotFound:
		message = "no project of this workspace has that slug or alias; list them with `hep approvals projects`"
	case hepa.ProjectInvalid:
		message = "the project is invalid"
		if flag, ok := projectFlags[problem.Field]; ok {
			message = flag + " is invalid"
		}

		if detail != "" {
			message += ": " + detail
		}

		detail = ""
	case hepa.ProjectExists:
		message = "that slug is already a project's slug or alias (slugs stay reserved after a delete or merge)"
	case hepa.RepositoryAssigned:
		message = "a repository already belongs to another project"
		if problem.Project != "" {
			message = "a repository already belongs to project " + gateway.Clean(problem.Project, maxProjectText)
		}

		message += "; remove it there first"
		detail = ""
	case hepa.ProjectMergeSelf:
		message = "a project cannot be merged into itself"
	case hepa.RoleRequired:
		message = "only workspace owners and admins can change projects"
	case hepa.RecentSignInRequired:
		message = projectWriters
		detail = ""
	default:
		return apiError(err)
	}

	if detail != "" {
		message += " (" + detail + ")"
	}

	return exit.With(exit.CodeOf(apiError(err)), errors.New(message))
}

// unknownProject refuses a --project that names no existing project, listing
// the ones the api offered.
func unknownProject(projects []hepa.ProjectRef) error {
	if len(projects) == 0 {
		return exit.New(exit.Usage, "--project names no project, and the workspace has none; create one with "+
			"`hep approvals projects create --name NAME`")
	}

	var text strings.Builder

	text.WriteString("--project names no project of this workspace; use a name, slug or alias of one of these:")

	for _, project := range projects {
		fmt.Fprintf(&text, "\n  %s (%s)", gateway.Clean(project.Name, maxProjectText),
			gateway.Clean(project.Slug, maxProjectText))
	}

	return exit.New(exit.Usage, text.String())
}
