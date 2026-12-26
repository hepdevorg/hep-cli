package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/bytedance/sonic"
)

// SpendingAmount is a sum of charges in millionths of a US dollar. Micros sums
// the known charges only; Unknown counts the requests without one.
type SpendingAmount struct {
	Micros  *int64 `json:"micros"`
	Unknown *int64 `json:"unknown"`
}

// maxMicros is far above any real amount: a larger one is a broken answer.
const maxMicros = 1 << 53

func (a *SpendingAmount) valid() bool {
	return a != nil && a.Micros != nil && a.Unknown != nil && *a.Micros >= 0 && *a.Micros <= maxMicros &&
		*a.Unknown >= 0
}

// Known is the charged amount; false when no charge is known although
// there were requests, which is not the same as nothing spent.
func (a *SpendingAmount) Known() (int64, bool) {
	if a == nil || *a.Micros == 0 && *a.Unknown > 0 {
		return 0, false
	}

	return *a.Micros, true
}

// SpendingBudget is a budget that limits the person. One of their own has
// LimitMicros and Spent, one shared with the workspace only RemainingPercent,
// which the Gateway rounds down to 5 points.
type SpendingBudget struct {
	Shared           *bool           `json:"shared"`
	Period           string          `json:"period"`
	ResetsAt         *time.Time      `json:"resets_at"`
	LimitMicros      *int64          `json:"limit_micros"`
	Spent            *SpendingAmount `json:"spent"`
	RemainingPercent *int            `json:"remaining_percent"`
}

func (b *SpendingBudget) valid() bool {
	switch {
	case b.Shared == nil:
		return false
	case *b.Shared:
		return b.RemainingPercent != nil && *b.RemainingPercent >= 0 && *b.RemainingPercent <= 100
	default:
		return b.LimitMicros != nil && *b.LimitMicros >= 0 && *b.LimitMicros <= maxMicros && b.Spent.valid()
	}
}

// Spending is what the Gateway charged for the person's own requests in this
// calendar month (UTC), and the budgets that limit them.
type Spending struct {
	Period string          `json:"period"`
	Spent  *SpendingAmount `json:"spent"`
	// Today is the part of Spent from this UTC day; nil from a Gateway that
	// does not tell yet.
	Today   *SpendingAmount  `json:"today"`
	Budgets []SpendingBudget `json:"budgets"`
	// Usage is nil from a Gateway that does not tell it.
	Usage *Usage `json:"-"`
	// AsOf is the Gateway's clock at the answer; zero when it does not tell.
	AsOf time.Time `json:"as_of"`
	// Limits are what is left on every limit that can stop the person; nil
	// from a Gateway that does not tell it.
	Limits []LimitSource `json:"-"`
}

var errSpending = errors.New("invalid Gateway spending response")

// SpendingRefused is a Gateway answer other than 200 to Spending.
type SpendingRefused struct{ Status int }

func (e *SpendingRefused) Error() string {
	return "the Gateway answered HTTP " + strconv.Itoa(e.Status) + " for spending"
}

// Spending reads the person's own spending with an access token of their
// sign-in; the Gateway admits no key here.
func (s *Service) Spending(ctx context.Context, profile Profile, token string) (Spending, error) {
	body, status, err := s.dataRead(ctx, profile, "/session/spending", token)
	if err != nil {
		return Spending{}, err
	}

	if status != http.StatusOK {
		return Spending{}, &SpendingRefused{Status: status}
	}

	var (
		spending Spending
		extra    struct {
			Usage  json.RawMessage `json:"usage"`
			Limits json.RawMessage `json:"limits"`
		}
	)

	if sonic.Unmarshal(body, &spending) != nil || sonic.Unmarshal(body, &extra) != nil || spending.Period != "month" ||
		!spending.Spent.valid() ||
		spending.Today != nil && !spending.Today.valid() ||
		spending.Budgets == nil {
		return Spending{}, errSpending
	}

	for i := range spending.Budgets {
		if !spending.Budgets[i].valid() {
			return Spending{}, errSpending
		}
	}

	spending.Usage, spending.Limits = readUsage(extra.Usage), readLimits(extra.Limits)

	return spending, nil
}
