package flows

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Run is one execution of a Workflow. Input, Output and Error are JSON.
type Run struct {
	ID         string `json:"id"`
	WorkflowID string `json:"workflow_id"`
	Kind       string `json:"kind"`
	Status     string `json:"status"`
	// QueueReason is concurrency_limit while a queued production Run waits
	// for a slot under its Workflow's concurrency cap.
	QueueReason *string `json:"queue_reason"`
	VersionID   *string `json:"version_id"`
	// VersionNumber is the number of the Version the Run executes; null for
	// a Test run of the Draft, whose DraftRevision is the Draft revision it
	// snapshotted.
	VersionNumber    *int            `json:"version_number"`
	DraftRevision    *int64          `json:"draft_revision"`
	Trigger          string          `json:"trigger"`
	TriggerID        *string         `json:"trigger_id"`
	DedupeKey        *string         `json:"dedupe_key"`
	ParentRunID      *string         `json:"parent_run_id"`
	Depth            int             `json:"depth"`
	StartedByUserID  *string         `json:"started_by_user_id"`
	ServiceAccount   *string         `json:"service_account"`
	PromotedByUserID *string         `json:"promoted_by_user_id"`
	Input            json.RawMessage `json:"input"`
	Output           json.RawMessage `json:"output"`
	Error            *RunError       `json:"error"`
	StepCount        int             `json:"step_count"`
	ActiveMs         int64           `json:"active_ms"`
	// ModelTokens are the model tokens its hep.llm steps used so far.
	ModelTokens       ModelTokens `json:"model_tokens"`
	CancelRequestedAt *time.Time  `json:"cancel_requested_at"`
	CreatedAt         time.Time   `json:"created_at"`
	StartedAt         *time.Time  `json:"started_at"`
	FinishedAt        *time.Time  `json:"finished_at"`
}

// ModelTokens are a Run's model tokens, input and output, every attempt
// counted.
type ModelTokens struct {
	Input  int64 `json:"input"`
	Output int64 `json:"output"`
}

// RunError is why a Run failed: a stable code and the step error, if any.
type RunError struct {
	Code  string     `json:"code"`
	Title string     `json:"title"`
	Step  *StepError `json:"step,omitempty"`
}

// StepError is a step's failure.
type StepError struct {
	Type     string `json:"type"`
	Status   int    `json:"status,omitempty"`
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"`
	Instance string `json:"instance,omitempty"`
}

// RunStep is one journaled step execution.
type RunStep struct {
	Seq        int             `json:"seq"`
	Path       string          `json:"path"`
	Attempt    int             `json:"attempt"`
	Task       string          `json:"task"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	Input      json.RawMessage `json:"input"`
	Output     json.RawMessage `json:"output"`
	Error      *StepError      `json:"error"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at"`
	DurationMs int64           `json:"duration_ms"`
	// ModelUsage is a hep.llm step attempt's model usage; nil on other steps.
	ModelUsage *ModelUsage `json:"model_usage,omitempty"`
}

// ModelUsage is a hep.llm step attempt's model, tokens, Gateway request IDs
// and the credential source hepos Gateway named for it (workspace: a
// workspace provider connection, platform: hepos credits, user: a person's
// own subscription; nil when Gateway named none).
type ModelUsage struct {
	Model            *string  `json:"model"`
	InputTokens      int64    `json:"input_tokens"`
	OutputTokens     int64    `json:"output_tokens"`
	RequestIDs       []string `json:"request_ids"`
	CredentialSource *string  `json:"credential_source"`
}

// RunWithSteps is a Run with its step journal.
type RunWithSteps struct {
	Run

	Steps []RunStep `json:"steps"`
}

// RunStart starts a manual Run: Input is any JSON value (nil is null);
// DedupeKey, when set, answers the Run it already started within 24 hours.
type RunStart struct {
	Input     any    `json:"input,omitempty"`
	DedupeKey string `json:"dedupe_key,omitempty"`
}

// TestRunStart starts a Test run of Version number Version, or of the Draft
// as it is now when Version is zero; Input is any JSON value (nil is null).
type TestRunStart struct {
	Version int `json:"version,omitempty"`
	Input   any `json:"input,omitempty"`
}

// RunFilter selects Runs; empty fields select all. Cursor is the previous
// page's NextCursor.
type RunFilter struct {
	WorkflowID string
	VersionID  string
	Status     string
	Kind       string
	Trigger    string
	Limit      int
	Cursor     string
}

// RunPage is one page of Runs, newest first.
type RunPage struct {
	Items      []Run  `json:"items"`
	NextCursor string `json:"next_cursor"`
}

func runPath(id string) string { return "/v1/runs/" + url.PathEscape(id) }

// StartRun starts a manual production Run of the Workflow's Active version
// (startRun).
func (c *Client) StartRun(ctx context.Context, workflowID string, in RunStart) (Run, error) {
	var r Run

	err := c.call(ctx, http.MethodPost, workflowPath(workflowID)+"/runs", in, &r)

	return r, err
}

// StartTestRun starts a Test run of a Version or the Draft (startTestRun).
// An invalid Draft is a draft_invalid whose DetailsOf carries its problems.
func (c *Client) StartTestRun(ctx context.Context, workflowID string, in TestRunStart) (Run, error) {
	var r Run

	err := c.call(ctx, http.MethodPost, workflowPath(workflowID)+"/test-runs", in, &r)

	return r, err
}

// ListRuns is one page of the Workspace's Runs selected by f (listRuns).
func (c *Client) ListRuns(ctx context.Context, f RunFilter) (RunPage, error) {
	q := url.Values{}

	for k, v := range map[string]string{
		"workflow_id": f.WorkflowID, "version_id": f.VersionID, "status": f.Status, "kind": f.Kind,
		"trigger": f.Trigger, "cursor": f.Cursor,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}

	if f.Limit != 0 {
		q.Set("limit", strconv.Itoa(f.Limit))
	}

	path := "/v1/runs"
	if len(q) != 0 {
		path += "?" + q.Encode()
	}

	var p RunPage

	err := c.call(ctx, http.MethodGet, path, nil, &p)

	return p, err
}

// GetRun is a Run with its step journal (getRun).
func (c *Client) GetRun(ctx context.Context, id string) (RunWithSteps, error) {
	var r RunWithSteps

	err := c.call(ctx, http.MethodGet, runPath(id), nil, &r)

	return r, err
}

// CancelRun cancels a Run (cancelRun): at once when queued or waiting, at the
// next step boundary when running.
func (c *Client) CancelRun(ctx context.Context, id string) (Run, error) {
	var r Run

	err := c.call(ctx, http.MethodPost, runPath(id)+"/cancel", nil, &r)

	return r, err
}
