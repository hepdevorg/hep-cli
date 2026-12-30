package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const repoFlagHelp = "; write `owner/name` or github.com/owner/name"

func projectsCommand(env *Env) *cobra.Command {
	var envName string

	group := &cobra.Command{
		Use:   "projects",
		Short: "List, add or change the workspace's projects",
		Long: "List, add or change the projects of the selected workspace and their GitHub repositories, as hepos " +
			"Accounts keeps them for every product. Members can list them; owners and admins can add and change " +
			"them. Merge and remove projects in the console.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")
	group.AddCommand(projectsListCommand(env, &envName), projectsCreateCommand(env, &envName),
		projectsUpdateCommand(env, &envName))

	return group
}

func projectsListCommand(env *Env, envName *string) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the projects, their slugs and repositories",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := newProjects(env, cmd, *envName)
			if err != nil {
				return err
			}

			return p.list(cmd.Context())
		},
	}
}

func projectsCreateCommand(env *Env, envName *string) *cobra.Command {
	var (
		name, slug string
		repos      []string
	)

	command := &cobra.Command{
		Use:   "create --name NAME",
		Short: "Add a project",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(name) == "" {
				return exit.New(exit.Usage, "--name is required")
			}

			change := accountapi.ProjectChange{Name: &name}
			if cmd.Flags().Changed("slug") {
				change.Slug = &slug
			}

			if len(repos) > 0 {
				full := fullRepositories(repos)
				change.Repositories = &full
			}

			p, err := newProjects(env, cmd, *envName)
			if err != nil {
				return err
			}

			return p.save("Added", func(token string, workspace uuid.UUID) (accountapi.Project, error) {
				return p.person.CreateProject(cmd.Context(), token, workspace, change)
			})
		},
	}
	command.Flags().StringVar(&name, "name", "", "The project's `name`")
	command.Flags().StringVar(&slug, "slug", "", "Its `slug`, instead of one made from the name")
	command.Flags().StringArrayVar(&repos, "repo", nil, "A repository, the main one first (repeatable)"+repoFlagHelp)

	return command
}

func projectsUpdateCommand(env *Env, envName *string) *cobra.Command {
	var (
		name, slug string
		edit       repositoryEdit
	)

	command := &cobra.Command{
		Use:   "update <slug>",
		Short: "Rename a project or change its repositories",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
				return exit.New(exit.Usage, "usage: "+cmd.CommandPath()+" <slug>")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var change accountapi.ProjectChange
			if cmd.Flags().Changed("name") {
				change.Name = &name
			}

			if cmd.Flags().Changed("slug") {
				change.Slug = &slug
			}

			if change.Name == nil && change.Slug == nil && edit.empty() {
				return exit.New(
					exit.Usage,
					"nothing to change; pass --name, --slug, --repo, --add-repo or --remove-repo",
				)
			}

			if len(edit.all) > 0 && len(edit.add)+len(edit.remove) > 0 {
				return exit.New(
					exit.Usage,
					"--repo sets all repositories; don't combine it with --add-repo or --remove-repo",
				)
			}

			p, err := newProjects(env, cmd, *envName)
			if err != nil {
				return err
			}

			return p.save("Saved", func(token string, workspace uuid.UUID) (accountapi.Project, error) {
				return p.update(cmd.Context(), token, workspace, strings.TrimSpace(args[0]), change, edit)
			})
		},
	}
	command.Flags().StringVar(&name, "name", "", "The new `name`")
	command.Flags().StringVar(&slug, "slug", "", "The new `slug`; the old one keeps naming the project")
	command.Flags().StringArrayVar(&edit.all, "repo", nil,
		"Set all repositories, the main one first (repeatable)"+repoFlagHelp)
	command.Flags().StringArrayVar(&edit.add, "add-repo", nil, "Add a repository and keep the others (repeatable)"+
		repoFlagHelp)
	command.Flags().StringArrayVar(&edit.remove, "remove-repo", nil, "Remove a repository and keep the others "+
		"(repeatable)"+repoFlagHelp)

	return command
}

// repositoryEdit is all, or the saved repositories with add and without remove.
type repositoryEdit struct{ all, add, remove []string }

func (e repositoryEdit) empty() bool { return len(e.all)+len(e.add)+len(e.remove) == 0 }

func (e repositoryEdit) onto(saved []string) ([]string, error) {
	if len(e.all) > 0 {
		return fullRepositories(e.all), nil
	}

	next := slices.Clone(saved)

	for i, repository := range fullRepositories(e.remove) {
		at := slices.Index(next, repository)
		if at < 0 {
			return nil, exit.New(exit.NotFound, "the project doesn't have --remove-repo number "+strconv.Itoa(i+1)+
				"; nothing was changed")
		}

		next = slices.Delete(next, at, at+1)
	}

	for _, repository := range fullRepositories(e.add) {
		if !slices.Contains(next, repository) {
			next = append(next, repository)
		}
	}

	return next, nil
}

// fullRepositories writes repositories as Accounts keeps them: in lower case,
// with owner/name on GitHub. Accounts checks their form.
func fullRepositories(raw []string) []string {
	full := make([]string, len(raw))
	for i, repository := range raw {
		full[i] = strings.ToLower(strings.TrimSpace(repository))
		if strings.Count(full[i], "/") == 1 {
			full[i] = "github.com/" + full[i]
		}
	}

	return full
}

// projects is one `hep projects` command.
type projects struct {
	cmd     *cobra.Command
	service *gateway.Service
	profile gateway.Profile
	person  *accountapi.Person
}

func newProjects(env *Env, cmd *cobra.Command, envName string) (*projects, error) {
	run, err := newSignInRun(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{Timeout: 20 * time.Second}
	if hooks := env.Gateway; hooks != nil && hooks.HTTP != nil {
		*httpClient = *hooks.HTTP
	}

	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirects are not allowed for Accounts requests")
	}

	person, err := accountapi.NewPerson(
		accountapi.PersonConfig{BaseURL: run.profile.AccountsAPI, HTTPClient: httpClient})
	if err != nil {
		return nil, err
	}

	return &projects{cmd: cmd, service: run.service, profile: run.profile, person: person}, nil
}

func (p *projects) list(ctx context.Context) error {
	var selected uuid.UUID

	listed, err := asAccountsPerson(ctx, p.service, p.profile,
		func(token string, workspace uuid.UUID) ([]accountapi.Project, error) {
			selected = workspace

			return p.person.Projects(ctx, token, workspace)
		})
	if err != nil {
		return projectRefusal(err)
	}

	if jsonOutput(p.cmd) {
		return printJSON(p.cmd, struct {
			Env         string               `json:"env"`
			WorkspaceID uuid.UUID            `json:"workspace_id"`
			Projects    []accountapi.Project `json:"projects"`
		}{p.profile.Name, selected, append([]accountapi.Project{}, listed...)})
	}

	if len(listed) == 0 {
		_, err = fmt.Fprintln(p.cmd.OutOrStdout(), "The workspace has no projects yet.")

		return err
	}

	w := tabwriter.NewWriter(p.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSLUG\tREPOSITORIES")

	for i := range listed {
		fmt.Fprintf(w, "%s\t%s\t%s\n", terminalText(listed[i].Name), terminalText(listed[i].Slug),
			first(terminalText(strings.Join(listed[i].Repositories, ", ")), "-"))
	}

	return w.Flush()
}

func (p *projects) update(
	ctx context.Context, token string, workspace uuid.UUID, slug string,
	change accountapi.ProjectChange, edit repositoryEdit,
) (accountapi.Project, error) {
	listed, err := p.person.Projects(ctx, token, workspace)
	if err != nil {
		return accountapi.Project{}, err
	}

	slug = strings.ToLower(slug)

	at := slices.IndexFunc(listed, func(project accountapi.Project) bool {
		return project.Slug == slug || slices.Contains(project.Aliases, slug)
	})
	if at < 0 {
		return accountapi.Project{}, &accountapi.Error{Status: http.StatusNotFound, Code: accountapi.ProjectNotFound}
	}

	change.Revision = listed[at].Revision

	if !edit.empty() {
		repositories, err := edit.onto(listed[at].Repositories)
		if err != nil {
			return accountapi.Project{}, err
		}

		change.Repositories = &repositories
	}

	return p.person.UpdateProject(ctx, token, workspace, listed[at].ID, change)
}

func (p *projects) save(done string, call func(token string, workspace uuid.UUID) (accountapi.Project, error)) error {
	var selected uuid.UUID

	project, err := asAccountsPerson(p.cmd.Context(), p.service, p.profile,
		func(token string, workspace uuid.UUID) (accountapi.Project, error) {
			selected = workspace

			return call(token, workspace)
		})
	if err != nil {
		return projectRefusal(err)
	}

	if jsonOutput(p.cmd) {
		return printJSON(p.cmd, struct {
			Env         string             `json:"env"`
			WorkspaceID uuid.UUID          `json:"workspace_id"`
			Project     accountapi.Project `json:"project"`
		}{p.profile.Name, selected, project})
	}

	_, err = fmt.Fprintf(p.cmd.OutOrStdout(), "%s %s (%s). Repositories: %s\n", done, terminalText(project.Name),
		terminalText(project.Slug), first(terminalText(strings.Join(project.Repositories, ", ")), "none"))

	return err
}

// projectRefusal is a failed request as hep reports it.
func projectRefusal(err error) error {
	refusal, ok := errors.AsType[*accountapi.Error](err)
	if !ok {
		return err
	}

	failure := &apiFailure{code: problemExit(refusal.Status), problem: refusal.Code}

	switch refusal.Code {
	case accountapi.InvalidToken, accountapi.SessionEnded:
		failure.next = "hep login --replace"
		failure.message = "hep's hepos sign-in has ended; run `" + failure.next + "`"
	case accountapi.RoleRequired:
		failure.message = "only an owner or admin of the workspace can add or change projects"
	case accountapi.InvalidProject:
		failure.message = "hepos Accounts refused the name, slug or a repository; names and slugs need a letter or " +
			"number, and repositories the form owner/name"
	case accountapi.ProjectNotFound:
		failure.next = "hep projects list"
		failure.message = "the selected workspace has no project with this slug; run `" + failure.next + "`"
	case accountapi.ProjectExists:
		failure.message = "another project has or had this slug; choose another one with --slug"
	case accountapi.ProjectChanged:
		failure.message = "someone changed the project at the same time; nothing was saved. Run the command again"
	case accountapi.RepositoryAssigned:
		failure.next = "hep projects list"
		failure.message = "a repository belongs to another project already; nothing was saved. Run `" + failure.next +
			"` to see which"
	case accountapi.ProjectLimit:
		failure.code, failure.message = exit.Blocked, "the workspace can't have more projects"
	case accountapi.RepositoryLimit:
		failure.code, failure.message = exit.Blocked, "the project can't have that many repositories"
	case accountapi.WorkspaceArchived:
		failure.code, failure.message = exit.Blocked, "this workspace is archived"
	case accountapi.RateLimited:
		failure.code, failure.message = exit.Blocked, "too many requests to hepos Accounts; try again shortly"
	case "workspace_not_found":
		failure.next = "hep workspaces list"
		failure.message = "you are not a member of the selected workspace; run `hep workspaces list`, " +
			"then `hep workspaces use <name-or-id>`"
	default:
		if refusal.Status == http.StatusNotFound {
			failure.code, failure.problem = exit.Blocked, "unsupported"
			failure.message = "this hepos Accounts has no projects yet"

			break
		}

		failure.problem = first(refusal.Code, "http_"+strconv.Itoa(refusal.Status))
		failure.message = fmt.Sprintf("Accounts request failed (HTTP %d)", refusal.Status)
	}

	return failure
}
