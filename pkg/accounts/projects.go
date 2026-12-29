package accounts

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
)

// Problem codes of projects.
const (
	InvalidProject     = "invalid_project"
	ProjectNotFound    = "project_not_found"
	ProjectExists      = "project_exists"
	ProjectChanged     = "project_changed"
	ProjectLimit       = "project_limit"
	RepositoryAssigned = "repository_assigned"
	RepositoryLimit    = "repository_limit"
	WorkspaceArchived  = "workspace_archived"
	RoleRequired       = "workspace_role_required"
)

// Project is a workspace's project. Aliases are its earlier slugs and those
// of projects merged into it. Repositories are github.com/<owner>/<name> in
// lower case, the main one first.
type Project struct {
	ID           uuid.UUID `json:"id"`
	Name         string    `json:"name"`
	Slug         string    `json:"slug"`
	Aliases      []string  `json:"aliases"`
	Repositories []string  `json:"repositories"`
	Revision     int64     `json:"revision"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// ProjectChange is what to save of a project; nil keeps the saved value.
// Revision is the one the change started from, and is left out for a new project.
type ProjectChange struct {
	Revision     int64     `json:"revision,omitempty"`
	Name         *string   `json:"name,omitempty"`
	Slug         *string   `json:"slug,omitempty"`
	Repositories *[]string `json:"repositories,omitempty"`
}

// Projects lists the workspace's projects. accessToken is the device
// session's AccountAudience token.
func (p *Person) Projects(ctx context.Context, accessToken string, workspace uuid.UUID) ([]Project, error) {
	if accessToken == "" {
		return nil, errNoToken
	}

	var answer struct {
		Projects []Project `json:"projects"`
	}

	err := p.call(ctx, http.MethodGet, p.projectsURL(workspace), accessToken, nil, &answer)

	return answer.Projects, err
}

// CreateProject adds a project; without a slug, it gets its name's.
func (p *Person) CreateProject(
	ctx context.Context, accessToken string, workspace uuid.UUID, change ProjectChange,
) (Project, error) {
	return p.saveProject(ctx, http.MethodPost, p.projectsURL(workspace), accessToken, change)
}

// UpdateProject changes the project, or refuses with ProjectChanged when it
// no longer has the revision the change names.
func (p *Person) UpdateProject(
	ctx context.Context, accessToken string, workspace, project uuid.UUID, change ProjectChange,
) (Project, error) {
	return p.saveProject(ctx, http.MethodPatch, p.projectsURL(workspace)+"/"+project.String(), accessToken, change)
}

var errNoToken = errors.New("accountapi: projects need the person's access token")

func (p *Person) projectsURL(workspace uuid.UUID) string {
	return p.base + "/v1/workspaces/" + workspace.String() + "/projects"
}

func (p *Person) saveProject(
	ctx context.Context, method, address, accessToken string, change ProjectChange,
) (Project, error) {
	var project Project

	if accessToken == "" {
		return project, errNoToken
	}

	body, err := sonic.Marshal(change)
	if err != nil {
		return project, err
	}

	err = p.call(ctx, method, address, accessToken, body, &project)

	return project, err
}
