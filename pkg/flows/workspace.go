package flows

import (
	"context"
	"net/http"
)

// Actor is the caller as the API sees it. UserID and Role are nil for an
// automation key, which acts for the Workspace and is no Member.
type Actor struct {
	UserID     *string `json:"user_id"`
	Role       *string `json:"role"`
	Credential string  `json:"credential"`
	KeyID      *string `json:"key_id"`
}

// Workspace is the caller's Workspace and the service account its Runs act as.
type Workspace struct {
	WorkspaceID    string `json:"workspace_id"`
	Actor          Actor  `json:"actor"`
	ServiceAccount string `json:"service_account"`
}

// GetWorkspace is the caller's Workspace and the caller with their current
// role (getWorkspace).
func (c *Client) GetWorkspace(ctx context.Context) (Workspace, error) {
	var v Workspace

	err := c.call(ctx, http.MethodGet, "/v1/workspace", nil, &v)

	return v, err
}

// Membership is one of the signed-in person's Workspaces.
type Membership struct {
	WorkspaceID string `json:"workspace_id"`
	Name        string `json:"name"`
	Role        string `json:"role"`
}

// ListWorkspaces is the signed-in person's eligible Workspaces
// (listWorkspaces); API keys are refused.
func (c *Client) ListWorkspaces(ctx context.Context) ([]Membership, error) {
	var v struct {
		Workspaces []Membership `json:"workspaces"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/workspaces", nil, &v)

	return v.Workspaces, err
}

// Member is one Member of the Workspace.
type Member struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
	Role   string `json:"role"`
}

// ListMembers is the Workspace's Members by name (listMembers).
func (c *Client) ListMembers(ctx context.Context) ([]Member, error) {
	var v struct {
		Members []Member `json:"members"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/members", nil, &v)

	return v.Members, err
}
