package flows

import (
	"context"
	"net/http"
	"net/url"
)

// UsageTotals is metered usage; ChargeMicros is 0 during Preview.
type UsageTotals struct {
	Runs         int64 `json:"runs"`
	TestRuns     int64 `json:"test_runs"`
	Steps        int64 `json:"steps"`
	LLMTokens    int64 `json:"llm_tokens"`
	LLMInput     int64 `json:"llm_input_tokens"`
	LLMOutput    int64 `json:"llm_output_tokens"`
	ChargeMicros int64 `json:"charge_micros"`
}

// UsageDay is one Workflow's usage on one UTC day.
type UsageDay struct {
	UsageTotals

	WorkflowID string `json:"workflow_id"`
	Day        string `json:"day"`
}

// Usage is a window's usage per Workflow and day, and its totals.
type Usage struct {
	From   string      `json:"from"`
	To     string      `json:"to"`
	Items  []UsageDay  `json:"items"`
	Totals UsageTotals `json:"totals"`
}

// UsageFilter selects a window of UTC days (YYYY-MM-DD, inclusive; empty for
// the 30 days ending today) and optionally one Workflow.
type UsageFilter struct {
	From, To, WorkflowID string
}

// GetUsage is the Workspace's metered usage (getUsage).
func (c *Client) GetUsage(ctx context.Context, f UsageFilter) (Usage, error) {
	q := url.Values{}

	for k, v := range map[string]string{"from": f.From, "to": f.To, "workflow_id": f.WorkflowID} {
		if v != "" {
			q.Set(k, v)
		}
	}

	path := "/v1/usage"
	if len(q) != 0 {
		path += "?" + q.Encode()
	}

	var u Usage

	err := c.call(ctx, http.MethodGet, path, nil, &u)

	return u, err
}
