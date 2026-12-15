package flows

import (
	"context"
	"net/http"
	"time"
)

// AllowedCredential is one credential the policy allows, "credits" or
// "gateway:<connection id>", with its token budgets (nil: no limit): per
// Run, and per UTC day across the Workspace's Runs using it.
type AllowedCredential struct {
	Credential        string `json:"credential"`
	PerRunTokenBudget *int64 `json:"per_run_token_budget"`
	PerDayTokenBudget *int64 `json:"per_day_token_budget"`
}

// CredentialPolicy is the Workspace's Credential policy.
type CredentialPolicy struct {
	Credentials []AllowedCredential `json:"credentials"`
	UpdatedBy   *string             `json:"updated_by_user_id,omitempty"`
	UpdatedAt   *time.Time          `json:"updated_at,omitempty"`
}

// PolicyChange is one audited change of the policy.
type PolicyChange struct {
	ID          string           `json:"id"`
	ActorUserID string           `json:"actor_user_id"`
	At          time.Time        `json:"at"`
	Policy      CredentialPolicy `json:"policy"`
}

// GetCredentialPolicy is the Workspace's policy (getCredentialPolicy).
func (c *Client) GetCredentialPolicy(ctx context.Context) (CredentialPolicy, error) {
	var v CredentialPolicy

	err := c.call(ctx, http.MethodGet, "/v1/credential-policy", nil, &v)

	return v, err
}

// PutCredentialPolicy replaces the policy (putCredentialPolicy).
func (c *Client) PutCredentialPolicy(ctx context.Context, p CredentialPolicy) (CredentialPolicy, error) {
	if p.Credentials == nil {
		p.Credentials = []AllowedCredential{}
	}

	var v CredentialPolicy

	err := c.call(ctx, http.MethodPut, "/v1/credential-policy", struct {
		Credentials []AllowedCredential `json:"credentials"`
	}{p.Credentials}, &v)

	return v, err
}

// CredentialPolicyAudit lists the policy's changes (credentialPolicyAudit).
func (c *Client) CredentialPolicyAudit(ctx context.Context) ([]PolicyChange, error) {
	var v struct {
		Items []PolicyChange `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/credential-policy/audit", nil, &v)

	return v.Items, err
}

// PutWorkflowCredential chooses a Workflow's credential; nil clears it
// (putWorkflowCredential).
func (c *Client) PutWorkflowCredential(ctx context.Context, id string, credential *string) (Workflow, error) {
	var v Workflow

	err := c.call(ctx, http.MethodPut, workflowPath(id)+"/credential", struct {
		Credential *string `json:"credential"`
	}{credential}, &v)

	return v, err
}
