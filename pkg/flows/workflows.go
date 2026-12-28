package flows

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/bytedance/sonic"
)

// Workflow is one Workflow of the Workspace.
type Workflow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	OwnerUserID string `json:"owner_user_id"`
	State       string `json:"state"`
	// PausedReason is why a paused Workflow is paused: member or
	// consecutive_failures (auto-pause); PausedAt and PausedBy record when
	// and, for a Member, who.
	PausedReason *string    `json:"paused_reason"`
	PausedAt     *time.Time `json:"paused_at"`
	PausedBy     *string    `json:"paused_by_user_id"`
	// ConsecutiveFailures counts the production Runs that failed in a row
	// since the last success or resume.
	ConsecutiveFailures int `json:"consecutive_failures"`
	// ActiveVersionID is the Version triggers run, ActiveVersionNumber its
	// number; set only by Promotion and Rollback.
	ActiveVersionID     *string      `json:"active_version_id"`
	ActiveVersionNumber *int         `json:"active_version_number"`
	AutoRollback        AutoRollback `json:"auto_rollback"`
	// TokenBudgets is nil when the server does not have token budgets yet,
	// which is not the same as a Workflow without limits.
	TokenBudgets *TokenBudgets `json:"token_budgets,omitempty"`
	CreatedBy    string        `json:"created_by_user_id"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// ListedWorkflow is a Workflow of the list with its Activity.
type ListedWorkflow struct {
	Workflow

	Activity Activity `json:"activity"`
}

// Activity is what the list shows beside a Workflow: its latest production
// Run, its next schedule fire, its failed production Runs of the last seven
// days, its live webhooks and its Active version's message.
type Activity struct {
	LastRun              *RunRef    `json:"last_run"`
	NextFireAt           *time.Time `json:"next_fire_at"`
	Failures7d           int        `json:"failures_7d"`
	Webhooks             int        `json:"webhooks"`
	ActiveVersionMessage *string    `json:"active_version_message"`
}

// RunRef names one Run.
type RunRef struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// AutoRollback is a Workflow's auto-rollback guard setting: when Enabled,
// each promotion that replaces an Active version is rolled back once if its
// first After (1 to 10, default 3) production Runs fail.
type AutoRollback struct {
	Enabled bool `json:"enabled"`
	After   int  `json:"after,omitempty"`
}

// TokenBudgets are a Workflow's model token budgets (nil: no limit), each
// counting input and output tokens: per Run, and per UTC day across the
// Workflow's Runs. A Run, or its next model step, is refused with
// budget_exceeded once one is spent.
type TokenBudgets struct {
	PerRun *int64 `json:"per_run"`
	PerDay *int64 `json:"per_day"`
}

// ValidationProblem is one finding of Draft validation.
type ValidationProblem struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Column   int    `json:"column"`
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// Draft is a Workflow's one editable definition.
type Draft struct {
	WorkflowID string              `json:"workflow_id"`
	Source     string              `json:"source"`
	Revision   int64               `json:"revision"`
	Valid      bool                `json:"valid"`
	Problems   []ValidationProblem `json:"problems"`
	UpdatedBy  *string             `json:"updated_by_user_id"`
	UpdatedAt  time.Time           `json:"updated_at"`
	// Digest is the canonical definition's digest, as a Version's; nil while the Draft is invalid.
	Digest *string `json:"digest"`
}

// WorkflowWithDraft is a created Workflow with its first Draft.
type WorkflowWithDraft struct {
	Workflow

	Draft Draft `json:"draft"`
}

// Validation is a successful validation; Problems holds warnings only.
type Validation struct {
	Valid    bool                `json:"valid"`
	Problems []ValidationProblem `json:"problems"`
}

// ProblemDetails are a refusal's extension members: the Draft's current
// revision on revision_conflict, every problem on validation_failed.
type ProblemDetails struct {
	CurrentRevision *int64              `json:"current_revision"`
	Problems        []ValidationProblem `json:"problems"`
}

// DetailsOf decodes err's extension members (zero when err is not a refusal).
func DetailsOf(err error) ProblemDetails {
	var d ProblemDetails

	if p, ok := errors.AsType[*Problem](err); ok && len(p.raw) != 0 {
		_ = sonic.ConfigStd.Unmarshal(p.raw, &d) //nolint:errcheck // members absent: zero.
	}

	return d
}

func workflowPath(id string) string { return "/v1/workflows/" + url.PathEscape(id) }

// ListWorkflows lists the Workspace's Workflows in state ("" for every state
// but archived) with their Activity (listWorkflows).
func (c *Client) ListWorkflows(ctx context.Context, state string) ([]ListedWorkflow, error) {
	path := "/v1/workflows"
	if state != "" {
		path += "?state=" + url.QueryEscape(state)
	}

	var v struct {
		Items []ListedWorkflow `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, path, nil, &v)

	return v.Items, err
}

// CreateWorkflow creates a Workflow owned by the caller with its Draft
// (createWorkflow).
func (c *Client) CreateWorkflow(ctx context.Context, name, slug, source string) (WorkflowWithDraft, error) {
	var v WorkflowWithDraft

	err := c.call(ctx, http.MethodPost, "/v1/workflows", map[string]string{
		"name": name, "slug": slug, "source": source,
	}, &v)

	return v, err
}

// GetWorkflow is one Workflow (getWorkflow), without the activity the api
// answers beside it (ListWorkflows carries that).
func (c *Client) GetWorkflow(ctx context.Context, id string) (Workflow, error) {
	var v Workflow

	err := c.call(ctx, http.MethodGet, workflowPath(id), nil, &v)

	return v, err
}

// WorkflowUpdate renames, pauses or resumes a Workflow, or changes its token
// budgets; nil leaves a field.
type WorkflowUpdate struct {
	Name  *string `json:"name,omitempty"`
	State *string `json:"state,omitempty"`
	// TokenBudgets changes the budgets it names; name at least one.
	TokenBudgets *TokenBudgetsUpdate `json:"token_budgets,omitempty"`
}

// TokenBudgetsUpdate changes a Workflow's token budgets; nil leaves one as it
// is, and a Budget without Tokens removes its limit.
type TokenBudgetsUpdate struct {
	PerRun *Budget `json:"per_run,omitempty"`
	PerDay *Budget `json:"per_day,omitempty"`
}

// Budget is a token budget to set; nil Tokens is no limit.
type Budget struct{ Tokens *int64 }

// MarshalJSON is the tokens, or null.
func (b Budget) MarshalJSON() ([]byte, error) { return sonic.ConfigStd.Marshal(b.Tokens) }

// UpdateWorkflow applies u (updateWorkflow).
func (c *Client) UpdateWorkflow(ctx context.Context, id string, u WorkflowUpdate) (Workflow, error) {
	var v Workflow

	err := c.call(ctx, http.MethodPatch, workflowPath(id), u, &v)

	return v, err
}

// ArchiveWorkflow archives a Workflow (archiveWorkflow).
func (c *Client) ArchiveWorkflow(ctx context.Context, id string) (Workflow, error) {
	var v Workflow

	err := c.call(ctx, http.MethodPost, workflowPath(id)+"/archive", nil, &v)

	return v, err
}

// TransferWorkflow gives a Workflow to another Member (transferWorkflow).
func (c *Client) TransferWorkflow(ctx context.Context, id, ownerUserID string) (Workflow, error) {
	var v Workflow

	err := c.call(ctx, http.MethodPost, workflowPath(id)+"/transfer",
		map[string]string{"owner_user_id": ownerUserID}, &v)

	return v, err
}

// GetDraft is a Workflow's Draft (getDraft).
func (c *Client) GetDraft(ctx context.Context, id string) (Draft, error) {
	var v Draft

	err := c.call(ctx, http.MethodGet, workflowPath(id)+"/draft", nil, &v)

	return v, err
}

// PutDraft replaces the Draft at ifRevision (putDraft). A stale write is a
// revision_conflict whose DetailsOf carries the current revision. A name
// renames the Workflow in the same write.
func (c *Client) PutDraft(ctx context.Context, id, source string, ifRevision int64, name *string) (Draft, error) {
	var v Draft

	err := c.call(ctx, http.MethodPut, workflowPath(id)+"/draft", struct {
		Source     string  `json:"source"`
		IfRevision int64   `json:"if_revision"`
		Name       *string `json:"name,omitempty"`
	}{source, ifRevision, name}, &v)

	return v, err
}

// ValidateDraft validates source, or the stored Draft when source is nil
// (validateDraft). Errors are a validation_failed whose DetailsOf carries
// every problem.
func (c *Client) ValidateDraft(ctx context.Context, id string, source *string) (Validation, error) {
	var v Validation

	err := c.call(ctx, http.MethodPost, workflowPath(id)+"/draft/validate", struct {
		Source *string `json:"source,omitempty"`
	}{source}, &v)

	return v, err
}
