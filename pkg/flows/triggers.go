package flows

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Trigger is the live state of one Workflow trigger, kept by name across
// Versions. Input is JSON. State is on, paused or off (not in the Active
// version).
type Trigger struct {
	ID             string           `json:"id"`
	WorkflowID     string           `json:"workflow_id"`
	Name           string           `json:"name"`
	Kind           string           `json:"kind"`
	State          string           `json:"state"`
	Enabled        bool             `json:"enabled"`
	PausedAt       *time.Time       `json:"paused_at"`
	PausedByUserID *string          `json:"paused_by_user_id"`
	Input          json.RawMessage  `json:"input"`
	Schedule       *Schedule        `json:"schedule,omitempty"`
	Webhook        *Webhook         `json:"webhook,omitempty"`
	LastFire       *ScheduleFire    `json:"last_fire"`
	LastDelivery   *WebhookDelivery `json:"last_delivery"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

// Schedule is a schedule Trigger's expression in its IANA time zone, its
// next fire time (nil unless on) and its next fire times.
type Schedule struct {
	Cron          string      `json:"cron"`
	Timezone      string      `json:"timezone"`
	NextFireAt    *time.Time  `json:"next_fire_at"`
	NextFireTimes []time.Time `json:"next_fire_times"`
}

// Webhook describes a trigger's delivery path and sender profile (hepos or
// github). Deliveries require a secret. Secret is returned only on rotation;
// PreviousExpiresAt records when the previous secret stops working.
type Webhook struct {
	Path              string     `json:"path"`
	Verify            string     `json:"verify"`
	SecretStatus      string     `json:"secret_status"`
	Secret            string     `json:"secret,omitempty"`
	PreviousExpiresAt *time.Time `json:"previous_expires_at"`
}

// ScheduleFire is one fire time of a schedule: the Run it admitted, or why
// it was skipped.
type ScheduleFire struct {
	FireAt    time.Time `json:"fire_at"`
	Outcome   string    `json:"outcome"`
	Reason    *string   `json:"reason"`
	RunID     *string   `json:"run_id"`
	CreatedAt time.Time `json:"created_at"`
}

// FirePage is one page of a schedule's fires, newest first.
type FirePage struct {
	Items      []ScheduleFire `json:"items"`
	NextCursor string         `json:"next_cursor"`
}

func triggerPath(workflowID, name string) string {
	return workflowPath(workflowID) + "/triggers/" + url.PathEscape(name)
}

// ListTriggers is the live triggers of a Workflow's Active version (listTriggers).
func (c *Client) ListTriggers(ctx context.Context, workflowID string) ([]Trigger, error) {
	var out struct {
		Items []Trigger `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, workflowPath(workflowID)+"/triggers", nil, &out)

	return out.Items, err
}

// GetTrigger is one trigger by name (getTrigger).
func (c *Client) GetTrigger(ctx context.Context, workflowID, name string) (Trigger, error) {
	var t Trigger

	err := c.call(ctx, http.MethodGet, triggerPath(workflowID, name), nil, &t)

	return t, err
}

// PauseTrigger stops a trigger from firing until resumed (pauseTrigger).
func (c *Client) PauseTrigger(ctx context.Context, workflowID, name string) (Trigger, error) {
	var t Trigger

	err := c.call(ctx, http.MethodPost, triggerPath(workflowID, name)+"/pause", nil, &t)

	return t, err
}

// ResumeTrigger lets a paused trigger fire again, from now (resumeTrigger).
func (c *Client) ResumeTrigger(ctx context.Context, workflowID, name string) (Trigger, error) {
	var t Trigger

	err := c.call(ctx, http.MethodPost, triggerPath(workflowID, name)+"/resume", nil, &t)

	return t, err
}

// ListFires is one page of a schedule's fires (listFires); cursor is the
// previous page's NextCursor.
func (c *Client) ListFires(ctx context.Context, workflowID, name, cursor string, limit int) (FirePage, error) {
	var p FirePage

	err := c.call(ctx, http.MethodGet, pagePath(triggerPath(workflowID, name)+"/fires", cursor, limit), nil, &p)

	return p, err
}

// RotateTriggerSecret generates a webhook trigger's secret (its first one,
// or a replacement), answered once in Webhook.Secret (rotateTriggerSecret).
func (c *Client) RotateTriggerSecret(ctx context.Context, workflowID, name string) (Trigger, error) {
	var t Trigger

	err := c.call(ctx, http.MethodPost, triggerPath(workflowID, name)+"/rotate-secret", nil, &t)

	return t, err
}

// WebhookDelivery is one verified delivery of a webhook: the Run it
// admitted, the Run an earlier delivery with the same ID admitted
// (duplicate), or why it was skipped.
type WebhookDelivery struct {
	ID       string `json:"id"`
	Delivery string `json:"delivery"`
	// Event is the X-GitHub-Event of a github delivery; nil for hepos.
	Event      *string   `json:"event"`
	Outcome    string    `json:"outcome"`
	Reason     *string   `json:"reason"`
	RunID      *string   `json:"run_id"`
	ReceivedAt time.Time `json:"received_at"`
}

// DeliveryPage is one page of a webhook's deliveries, newest first.
type DeliveryPage struct {
	Items      []WebhookDelivery `json:"items"`
	NextCursor string            `json:"next_cursor"`
}

// ListDeliveries is one page of a webhook's deliveries (listDeliveries);
// cursor is the previous page's NextCursor.
func (c *Client) ListDeliveries(ctx context.Context, workflowID, name, cursor string, limit int) (
	DeliveryPage, error,
) {
	var p DeliveryPage

	err := c.call(ctx, http.MethodGet, pagePath(triggerPath(workflowID, name)+"/deliveries", cursor, limit), nil, &p)

	return p, err
}

// pagePath is path with the cursor and limit of a page.
func pagePath(path, cursor string, limit int) string {
	q := url.Values{}
	if cursor != "" {
		q.Set("cursor", cursor)
	}

	if limit != 0 {
		q.Set("limit", strconv.Itoa(limit))
	}

	if len(q) != 0 {
		path += "?" + q.Encode()
	}

	return path
}
