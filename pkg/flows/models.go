package flows

import (
	"context"
	"net/http"
)

// WorkflowModel is one model a Workflow's model steps can name.
type WorkflowModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Virtual     bool   `json:"virtual"`
}

// WorkflowModels is the models a Workflow's model steps can name. Listed:
// Items is what hepos Gateway offers the Workspace service account, which
// the steps run as, Virtual Models first. Otherwise Items is the built-in
// Virtual Models and Reason (gateway_not_connected, gateway_unavailable,
// gateway_token_refused) says why.
type WorkflowModels struct {
	Listed bool            `json:"listed"`
	Reason *string         `json:"reason"`
	Items  []WorkflowModel `json:"items"`
}

// ListWorkflowModels is the models Workflow id's model steps can name
// (listWorkflowModels).
func (c *Client) ListWorkflowModels(ctx context.Context, id string) (WorkflowModels, error) {
	var v WorkflowModels

	err := c.call(ctx, http.MethodGet, workflowPath(id)+"/models", nil, &v)

	return v, err
}
