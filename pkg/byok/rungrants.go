package byok

import (
	"context"
	"net/http"
)

// GrantConnection is a personal connection as a run grant would name it:
// whether Gateway lets a run grant spend on it now, and why not. It carries
// only display hints, never a credential.
type GrantConnection struct {
	ID       string
	Provider string
	// KeyHint is "…" and the key's last four characters, when Gateway shows one.
	KeyHint string
	// Eligible is Gateway's answer; a listing without it is never eligible.
	Eligible bool
	// IneligibleReason is Gateway's reason code, or "unknown" when it gave none.
	IneligibleReason string
	// OutputLimitEnforced is whether the provider receives each call's output
	// limit; a listing without it is not known to, so false.
	OutputLimitEnforced bool
}

// GrantConnections lists the caller's own personal connections with their
// run grant eligibility. Revoked connections are left out.
func (c *Client) GrantConnections(ctx context.Context) ([]GrantConnection, error) {
	type row struct {
		ID                  string  `json:"id"`
		Provider            string  `json:"provider"`
		Revoked             bool    `json:"revoked"`
		KeyLast4            string  `json:"key_last4"`
		KeyHint             string  `json:"key_hint"`
		RunGrantEligible    *bool   `json:"run_grant_eligible"`
		IneligibleReason    *string `json:"ineligible_reason"`
		OutputLimitEnforced bool    `json:"output_limit_enforced"`
	}

	rows, err := list[row](ctx, c, personalConnections)
	if err != nil {
		return nil, err
	}

	out := make([]GrantConnection, 0, len(rows))

	for _, r := range rows {
		if r.Revoked {
			continue
		}

		if !pathSegment(r.ID) || r.Provider == "" {
			return nil, errInvalidResponse
		}

		conn := GrantConnection{
			ID: r.ID, Provider: r.Provider, KeyHint: r.KeyHint, OutputLimitEnforced: r.OutputLimitEnforced,
		}
		if r.KeyLast4 != "" {
			conn.KeyHint = "…" + r.KeyLast4
		}

		switch {
		case r.RunGrantEligible == nil:
			conn.IneligibleReason = "unknown"
		case *r.RunGrantEligible:
			conn.Eligible = true
		case r.IneligibleReason == nil || *r.IneligibleReason == "":
			conn.IneligibleReason = "unknown"
		default:
			conn.IneligibleReason = *r.IneligibleReason
		}

		out = append(out, conn)
	}

	return out, nil
}

// Model is one model a personal connection lists. RunGrantAvailable is
// whether a run grant may name it; a listing without it is not.
type Model struct {
	Slug              string `json:"slug"`
	DisplayName       string `json:"display_name"`
	RunGrantAvailable bool   `json:"run_grant_available"`
	// MaxOutputTokens is the most output tokens a run grant call for this
	// model can ask for; nil when unknown.
	MaxOutputTokens *int64 `json:"max_output_tokens"`
}

// ConnectionModels lists the models the caller's own connection serves.
func (c *Client) ConnectionModels(ctx context.Context, connection string) ([]Model, error) {
	if !pathSegment(connection) {
		return nil, errInvalidResponse
	}

	models, err := list[Model](ctx, c, personalConnections+"/"+connection+"/models")
	if err != nil {
		return nil, err
	}

	for _, model := range models {
		if model.Slug == "" {
			return nil, errInvalidResponse
		}
	}

	return models, nil
}

// Fee is an exact amount in microdollars.
type Fee struct {
	AmountMicros int64  `json:"amount_micros"`
	Currency     string `json:"currency"`
}

// BYOKPlan is the workspace's plan for requests served by provider
// connections. RequestFee is nil when the plan's charge per request is not
// one fixed amount.
type BYOKPlan struct {
	PlanName   string `json:"plan_name"`
	RequestFee *Fee   `json:"request_fee"`
}

// WorkspaceBYOKPlan reads the workspace's BYOK plan and its request fee.
func (c *Client) WorkspaceBYOKPlan(ctx context.Context) (BYOKPlan, error) {
	var plan struct {
		PlanName   *string `json:"plan_name"`
		RequestFee *struct {
			AmountMicros *int64 `json:"amount_micros"`
			Currency     string `json:"currency"`
		} `json:"request_fee"`
	}

	if err := c.request(ctx, http.MethodGet, "/byok-plan", nil, &plan); err != nil {
		return BYOKPlan{}, err
	}

	// A Gateway without plan_name predates the fee: the fee is unknown, never zero.
	if plan.PlanName == nil {
		return BYOKPlan{}, nil
	}

	if plan.RequestFee == nil {
		return BYOKPlan{PlanName: *plan.PlanName}, nil
	}

	// A fee without its amount is unknown, never $0.
	if plan.RequestFee.Currency != "USD" || plan.RequestFee.AmountMicros == nil || *plan.RequestFee.AmountMicros < 0 {
		return BYOKPlan{}, errInvalidResponse
	}

	return BYOKPlan{
		PlanName:   *plan.PlanName,
		RequestFee: &Fee{AmountMicros: *plan.RequestFee.AmountMicros, Currency: plan.RequestFee.Currency},
	}, nil
}

// Credits is what the workspace's credit balance admits. With UnknownCharges
// above zero Gateway refuses every request, even a free one; Exhausted
// refuses every request that may be charged.
type Credits struct {
	Exhausted      bool
	UnknownCharges int64
}

// Credits reads the workspace's credit balance.
func (c *Client) Credits(ctx context.Context) (Credits, error) {
	var credits struct {
		Exhausted      *bool  `json:"exhausted"`
		UnknownCharges *int64 `json:"unknown_charges"`
	}

	if err := c.request(ctx, http.MethodGet, "/credits", nil, &credits); err != nil {
		return Credits{}, err
	}

	if credits.Exhausted == nil || credits.UnknownCharges == nil || *credits.UnknownCharges < 0 {
		return Credits{}, errInvalidResponse
	}

	return Credits{Exhausted: *credits.Exhausted, UnknownCharges: *credits.UnknownCharges}, nil
}
