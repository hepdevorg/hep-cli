package arena

import (
	"context"
	"net/http"
	"net/url"
)

const deploymentsPath = "/api/hep/deployments"

// Deployment is what a room's card says about a deployment that starts.
type Deployment struct {
	Room        string `json:"room,omitempty"`
	Title       string `json:"title"`
	Environment string `json:"environment"`
	Version     string `json:"version"`
	URL         string `json:"url,omitempty"`
	ChangesURL  string `json:"changesUrl,omitempty"`
	State       string `json:"state,omitempty"`
	Step        string `json:"step,omitempty"`
}

// DeploymentChange is what happened since. What is empty stays as it was.
type DeploymentChange struct {
	State string `json:"state,omitempty"`
	Step  string `json:"step,omitempty"`
	URL   string `json:"url,omitempty"`
}

// StartedDeployment is a deployment's card. Its ID changes it.
type StartedDeployment struct {
	ID string `json:"id"`
	Posted
}

// StartDeployment posts a deployment's card to a room.
func (c Client) StartDeployment(
	ctx context.Context, accessToken string, deployment Deployment,
) (StartedDeployment, error) {
	var started StartedDeployment

	err := c.call(ctx, http.MethodPost, deploymentsPath, accessToken, deployment, &started)

	return started, err
}

// ChangeDeployment changes the card in its place. Only the person who started
// the deployment can.
func (c Client) ChangeDeployment(ctx context.Context, accessToken, id string, change DeploymentChange) error {
	var answer struct{}

	return c.call(ctx, http.MethodPatch, deploymentsPath+"/"+url.PathEscape(id), accessToken, change, &answer)
}
