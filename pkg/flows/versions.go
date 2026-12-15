package flows

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Test statuses of a Version.
const (
	TestPassed = "passed"
	TestFailed = "failed"
	TestNone   = "none"
)

// Version is an immutable snapshot of a Draft. Definition and Triggers are
// empty in lists; Triggers only GetVersion answers.
// TestStatus is the outcome of its latest finished Test run (TestRunID);
// PassedTestRunID is its latest passing one, the evidence Promotion needs.
type Version struct {
	ID              string    `json:"id"`
	WorkflowID      string    `json:"workflow_id"`
	Number          int       `json:"number"`
	AuthorUserID    *string   `json:"author_user_id"`
	Message         string    `json:"message"`
	Definition      string    `json:"definition"`
	Digest          string    `json:"digest"`
	CreatedAt       time.Time `json:"created_at"`
	TestStatus      string    `json:"test_status"`
	TestRunID       *string   `json:"test_run_id"`
	PassedTestRunID *string   `json:"passed_test_run_id"`
	// Triggers are the triggers its definition declares: what a Promotion
	// of it turns on.
	Triggers []VersionTrigger `json:"triggers"`
}

// VersionTrigger is one trigger a Version's definition declares; Cron and
// Timezone are a schedule's, nil for a webhook. Verify (hepos or github) and
// SecretStatus (set or none) are a webhook's, nil for a schedule.
type VersionTrigger struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	Cron     *string `json:"cron"`
	Timezone *string `json:"timezone"`
	Verify   *string `json:"verify"`
	// Paused is whether the trigger's kept row is paused: a promotion keeps
	// it paused.
	Paused       bool    `json:"paused"`
	SecretStatus *string `json:"secret_status"`
}

// VersionDiff is the unified diff between two Versions.
type VersionDiff struct {
	From int    `json:"from"`
	To   int    `json:"to"`
	Diff string `json:"diff"`
}

func versionPath(id string, number int) string {
	return workflowPath(id) + "/versions/" + strconv.Itoa(number)
}

// CreateVersion snapshots the Draft as the next Version (createVersion). An
// invalid Draft is a draft_invalid whose DetailsOf carries its problems. With
// ifRevision, a Draft at another revision is a revision_conflict.
func (c *Client) CreateVersion(ctx context.Context, id, message string, ifRevision *int64) (Version, error) {
	var v Version

	in := struct {
		Message    string `json:"message"`
		IfRevision *int64 `json:"if_revision,omitempty"`
	}{message, ifRevision}

	err := c.call(ctx, http.MethodPost, workflowPath(id)+"/versions", in, &v)

	return v, err
}

// ListVersions lists a Workflow's Versions, newest first (listVersions).
func (c *Client) ListVersions(ctx context.Context, id string) ([]Version, error) {
	var v struct {
		Items []Version `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, workflowPath(id)+"/versions", nil, &v)

	return v.Items, err
}

// GetVersion is Version number with its definition (getVersion).
func (c *Client) GetVersion(ctx context.Context, id string, number int) (Version, error) {
	var v Version

	err := c.call(ctx, http.MethodGet, versionPath(id, number), nil, &v)

	return v, err
}

// DiffVersion is the unified diff from Version from to Version number
// (diffVersion).
func (c *Client) DiffVersion(ctx context.Context, id string, number, from int) (VersionDiff, error) {
	var v VersionDiff

	err := c.call(ctx, http.MethodGet, versionPath(id, number)+"/diff?from="+strconv.Itoa(from), nil, &v)

	return v, err
}

// Kinds of a promotion.
const (
	PromotionPromote      = "promote"
	PromotionOverride     = "override"
	PromotionRollback     = "rollback"
	PromotionAutoRollback = "auto_rollback"
)

// Promotion is one entry of a Workflow's promotion history: who made which
// Version active, from which one, and on what grounds.
type Promotion struct {
	ID         string `json:"id"`
	WorkflowID string `json:"workflow_id"`
	// Number orders the Workflow's promotions, gap-free from 1.
	Number        int     `json:"number"`
	Kind          string  `json:"kind"`
	FromVersionID *string `json:"from_version_id"`
	FromVersion   *int    `json:"from_version"`
	ToVersionID   string  `json:"to_version_id"`
	ToVersion     int     `json:"to_version"`
	// ActorUserID is the Member who acted; nil for an automatic Rollback.
	ActorUserID       *string `json:"actor_user_id"`
	AccountableUserID string  `json:"accountable_user_id"`
	// Reason is an override's reason, or what tripped an automatic Rollback.
	Reason *string `json:"reason"`
	// TestRunID is the passing Test run of exactly ToVersion a promote
	// rests on.
	TestRunID *string `json:"test_run_id"`
	// AutoRollback is the promotion's auto-rollback guard; nil when
	// unguarded.
	AutoRollback *Guard `json:"auto_rollback"`
	// FailedRunIDs are the failed production Runs an automatic Rollback
	// answers, oldest first; nil for any other kind.
	FailedRunIDs []string  `json:"failed_run_ids"`
	CreatedAt    time.Time `json:"created_at"`
}

// Guard states of a promotion's auto-rollback guard.
const (
	GuardArmed      = "armed"
	GuardDisarmed   = "disarmed"
	GuardTripped    = "tripped"
	GuardSuperseded = "superseded"
)

// Guard is a promotion's auto-rollback guard: its threshold, the failures
// counted so far and its state.
type Guard struct {
	After    int    `json:"after"`
	Failures int    `json:"failures"`
	State    string `json:"state"`
}

// PromotionRequest promotes Version; OverrideReason (10 to 2000 characters,
// the Workflow owner or a Workspace admin only) promotes it without a
// passing Test run and is ignored when one exists.
type PromotionRequest struct {
	Version        int     `json:"version"`
	OverrideReason *string `json:"override_reason,omitempty"`
}

// Promote makes a Version the Active version (promote). Without a passing
// Test run of exactly that Version and without an override it is a 409
// test_required.
func (c *Client) Promote(ctx context.Context, id string, in PromotionRequest) (Promotion, error) {
	var p Promotion

	err := c.call(ctx, http.MethodPost, workflowPath(id)+"/promote", in, &p)

	return p, err
}

// Rollback re-promotes the previous Active version (rollback); without one
// it is a 409 no_previous_version.
func (c *Client) Rollback(ctx context.Context, id string) (Promotion, error) {
	var p Promotion

	err := c.call(ctx, http.MethodPost, workflowPath(id)+"/rollback", nil, &p)

	return p, err
}

// ListPromotions is a Workflow's promotion history, newest first
// (listPromotions).
func (c *Client) ListPromotions(ctx context.Context, id string) ([]Promotion, error) {
	var v struct {
		Items []Promotion `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, workflowPath(id)+"/promotions", nil, &v)

	return v.Items, err
}

// SetAutoRollback sets a Workflow's auto-rollback guard for its next
// promotions (putAutoRollback); After 0 means the default, 3.
func (c *Client) SetAutoRollback(ctx context.Context, id string, in AutoRollback) (Workflow, error) {
	var w Workflow

	err := c.call(ctx, http.MethodPut, workflowPath(id)+"/auto-rollback", in, &w)

	return w, err
}

// NotificationAutoRollback is the kind of notification an automatic
// Rollback leaves the Member who made the rolled-back promotion.
const NotificationAutoRollback = "auto_rollback"

// Notification is a console notification for the acting Member, with the
// promotion it concerns (for an automatic Rollback, its failed Runs).
type Notification struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	WorkflowID string     `json:"workflow_id"`
	Promotion  Promotion  `json:"promotion"`
	CreatedAt  time.Time  `json:"created_at"`
	ReadAt     *time.Time `json:"read_at"`
}

// ListNotifications is the acting Member's notifications, newest first,
// only unread ones when unread (listNotifications).
func (c *Client) ListNotifications(ctx context.Context, unread bool) ([]Notification, error) {
	var v struct {
		Items []Notification `json:"items"`
	}

	path := "/v1/notifications"
	if unread {
		path += "?unread=true"
	}

	err := c.call(ctx, http.MethodGet, path, nil, &v)

	return v.Items, err
}

// ReadNotification marks one of the acting Member's notifications read
// (readNotification).
func (c *Client) ReadNotification(ctx context.Context, id string) (Notification, error) {
	var n Notification

	err := c.call(ctx, http.MethodPost, "/v1/notifications/"+url.PathEscape(id)+"/read", nil, &n)

	return n, err
}
