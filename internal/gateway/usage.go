package gateway

import (
	"slices"
	"time"

	"github.com/bytedance/sonic"
)

// UsageCount is a number of tokens. Count sums the known ones only; Unknown
// counts the requests without a number.
type UsageCount struct {
	Count   *int64 `json:"count"`
	Unknown *int64 `json:"unknown"`
}

func (c *UsageCount) valid() bool {
	return c != nil && c.Count != nil && c.Unknown != nil && *c.Count >= 0 && *c.Count <= maxCount && *c.Unknown >= 0
}

// maxCount is far above any real number of tokens.
const maxCount = 1 << 60

// UsageTotals are the person's settled requests and what they cost whom. The
// amounts are apart on purpose: Charged is hepos's bill, the others are the
// provider's. An estimate prices at list price what has no known cost and
// includes the known cost beside it.
type UsageTotals struct {
	Requests *int64 `json:"requests"`
	// Input is the whole prompt; CachedInput is a part of it.
	Input                 *UsageCount     `json:"input_tokens"`
	CachedInput           *UsageCount     `json:"cached_input_tokens"`
	Output                *UsageCount     `json:"output_tokens"`
	Charged               *SpendingAmount `json:"charged"`
	OwnConnectionCost     *SpendingAmount `json:"own_connection_cost"`
	OwnConnectionEstimate *SpendingAmount `json:"own_connection_estimate"`
	WorkspaceKeyCost      *SpendingAmount `json:"workspace_key_cost"`
	WorkspaceKeyEstimate  *SpendingAmount `json:"workspace_key_estimate"`
}

func (t *UsageTotals) valid() bool {
	if t == nil || t.Requests == nil || *t.Requests < 0 {
		return false
	}

	for _, count := range [...]*UsageCount{t.Input, t.CachedInput, t.Output} {
		if !count.valid() {
			return false
		}
	}

	for _, amount := range [...]*SpendingAmount{
		t.Charged, t.OwnConnectionCost, t.OwnConnectionEstimate, t.WorkspaceKeyCost, t.WorkspaceKeyEstimate,
	} {
		if !amount.valid() {
			return false
		}
	}

	return true
}

// UsageModel is one model as one payer paid for it.
type UsageModel struct {
	// Model is text from a catalog, to be cleaned before it is shown.
	Model string `json:"model"`
	// PaidBy is hepos, own_connection or workspace_key; "" is another payer.
	PaidBy string `json:"paid_by,omitempty"`
	UsageTotals
}

// UsageOthers sums the Count models that Usage.Models leaves out.
type UsageOthers struct {
	Count *int64 `json:"count"`
	UsageTotals
}

// Usage is what the person used this calendar month (UTC), or from Since when
// the Gateway's records start later, and the part of it from this UTC day.
type Usage struct {
	Since  *time.Time   `json:"since"`
	Month  *UsageTotals `json:"month"`
	Today  *UsageTotals `json:"today"`
	Models []UsageModel `json:"models"`
	Others *UsageOthers `json:"other_models,omitempty"`
}

// maxUsageModels is how many models the Gateway names.
const maxUsageModels = 5

// readUsage is body, or nil when it is missing or not what hep expects: usage
// is an addition, and never costs the person the rest of their spending.
func readUsage(body []byte) *Usage {
	var usage *Usage
	if len(body) == 0 || sonic.Unmarshal(body, &usage) != nil || usage == nil {
		return nil
	}

	if usage.Since == nil || !usage.Month.valid() || !usage.Today.valid() || usage.Models == nil ||
		len(usage.Models) > maxUsageModels ||
		usage.Others != nil && (usage.Others.Count == nil || *usage.Others.Count < 1 || !usage.Others.valid()) {
		return nil
	}

	for i := range usage.Models {
		model := &usage.Models[i]
		if !model.valid() {
			return nil
		}

		if !slices.Contains([]string{"hepos", "own_connection", "workspace_key"}, model.PaidBy) {
			model.PaidBy = ""
		}
	}

	return usage
}
