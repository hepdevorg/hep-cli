package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// maxProjectText bounds one project name or slug hep prints.
const maxProjectText = 256

// projectsMoved tells someone who tries to change a project here where to.
const projectsMoved = "`hep approvals projects` only lists projects; add or change them with `hep projects`, and " +
	"merge or remove them in the hepos Accounts console"

func approvalsProjectsCommand(env *Env, envName *string) *cobra.Command {
	command := &cobra.Command{
		Use:   "projects",
		Short: "List the workspace's projects",
		Long: "List the workspace's projects, as hepos Approvals groups proposals by them. A repository " +
			"(github.com/<owner>/<name>) belongs to at most one project, which its proposals follow unless they " +
			"name another. hepos Accounts keeps the projects for every product: add or change them with " +
			"`hep projects`, and merge or remove them in its console.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return exit.New(exit.Usage, projectsMoved)
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return listProjects(env, cmd, *envName) },
	}
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return exit.New(exit.Usage, flagError(err).Error()+"; "+projectsMoved)
	})
	command.AddCommand(approvalsProjectsListCommand(env, envName))

	return command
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
		return apiError(err)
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
		_, err = fmt.Fprintln(
			run.out(),
			commandHints(cmd, "No projects. Create one with `hep projects create --name NAME`."),
		)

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

// unknownProject refuses a --project that names no existing project, listing
// the ones the api offered.
func unknownProject(projects []hepa.ProjectRef) error {
	if len(projects) == 0 {
		return exit.New(exit.Usage, "--project names no project, and the workspace has none; create one with "+
			"`hep projects create --name NAME`")
	}

	var text strings.Builder

	text.WriteString("--project names no project of this workspace; use a name, slug or alias of one of these:")

	for _, project := range projects {
		fmt.Fprintf(&text, "\n  %s (%s)", gateway.Clean(project.Name, maxProjectText),
			gateway.Clean(project.Slug, maxProjectText))
	}

	return exit.New(exit.Usage, text.String())
}
