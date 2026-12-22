package accounts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
)

// Run grant states (hepaccount ADR 0024). Reads report an open grant past its
// time as RunGrantExpired.
const (
	RunGrantOpen    = "open"
	RunGrantClosed  = "closed"
	RunGrantRevoked = "revoked"
	RunGrantExpired = "expired"
)

// Run grant problem codes.
const (
	// NotInteractive: the credential is not a person's interactive credential
	// for the workspace.
	NotInteractive = "credential_not_allowed"
	// FreshAuthenticationRequired: the sign-in is older than 15 minutes.
	FreshAuthenticationRequired = "fresh_authentication_required"
	// InvalidRunGrant: the request is outside ADR 0024's bounds.
	InvalidRunGrant = "invalid_run_grant"
	// RunGrantNotFound: no such grant of this person in the workspace.
	RunGrantNotFound = "run_grant_not_found"
)

// ErrNoAnswer is a run grant request whose outcome is unknown: the transport
// failed, Accounts answered 5xx, or its answer was unreadable. The request
// may have taken effect.
var ErrNoAnswer = errors.New("accountapi: hepos Accounts did not answer")

// RunGrant is one run grant (hepaccount ADR 0024): UserID lets ActingClient
// of Product spend on ConnectionID, for Model only, for Operation, up to
// MaxCalls calls and MaxOutputTokens output tokens.
type RunGrant struct {
	ID               uuid.UUID  `json:"id"`
	WorkspaceID      uuid.UUID  `json:"workspace_id"`
	UserID           uuid.UUID  `json:"user_id"`
	Product          string     `json:"product"`
	ActingClient     string     `json:"acting_client"`
	Operation        string     `json:"operation"`
	ConnectionID     uuid.UUID  `json:"connection_id"`
	Model            string     `json:"model"`
	MaxCalls         int32      `json:"max_calls"`
	MaxOutputTokens  int64      `json:"max_output_tokens"`
	State            string     `json:"state"`
	CreatedAt        time.Time  `json:"created_at"`
	FirstExchangeBy  time.Time  `json:"first_exchange_by"`
	FirstExchangedAt *time.Time `json:"first_exchanged_at"`
	ExpiresAt        time.Time  `json:"expires_at"`
}

// NewRunGrant is a run grant request. ExpiresIn is the first exchange window
// in seconds, 300 to 3600.
type NewRunGrant struct {
	Product         string    `json:"product"`
	ActingClient    string    `json:"acting_client"`
	Operation       string    `json:"operation"`
	ConnectionID    uuid.UUID `json:"connection_id"`
	Model           string    `json:"model"`
	MaxCalls        int32     `json:"max_calls"`
	MaxOutputTokens int64     `json:"max_output_tokens"`
	ExpiresIn       int64     `json:"expires_in"`
}

// RunGrantFilter narrows ListRunGrants; empty fields match every grant.
type RunGrantFilter struct {
	State     string
	Operation string
}

func (p *Person) runGrants(workspace uuid.UUID) string {
	return p.base + "/v1/workspaces/" + workspace.String() + "/run-grants"
}

// CreateRunGrant creates a run grant of the signed-in person in workspace.
// accessToken is the hepos CLI's device session token for that workspace. A
// sign-in older than 15 minutes is 428 FreshAuthenticationRequired.
func (p *Person) CreateRunGrant(
	ctx context.Context, accessToken string, workspace uuid.UUID, grant NewRunGrant,
) (RunGrant, error) {
	var answer RunGrant

	body, err := sonic.Marshal(grant)
	if err != nil {
		return answer, err
	}

	err = p.send(ctx, http.MethodPost, p.runGrants(workspace), accessToken, body, http.StatusCreated, &answer)

	return answer, err
}

// ListRunGrants lists the person's own grants in workspace, newest first, at
// most 100, narrowed by filter.
func (p *Person) ListRunGrants(
	ctx context.Context, accessToken string, workspace uuid.UUID, filter RunGrantFilter,
) ([]RunGrant, error) {
	var answer struct {
		RunGrants []RunGrant `json:"run_grants"`
	}

	query := url.Values{}
	if filter.State != "" {
		query.Set("state", filter.State)
	}

	if filter.Operation != "" {
		query.Set("operation", filter.Operation)
	}

	target := p.runGrants(workspace)
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	if err := p.send(ctx, http.MethodGet, target, accessToken, nil, http.StatusOK, &answer); err != nil {
		return nil, err
	}

	if answer.RunGrants == nil {
		return nil, ErrNoAnswer
	}

	return answer.RunGrants, nil
}

// RevokeRunGrant revokes the person's own grant and answers it. It is
// idempotent and needs no fresh sign-in; another person's grant is 404
// RunGrantNotFound.
func (p *Person) RevokeRunGrant(
	ctx context.Context, accessToken string, workspace, grant uuid.UUID,
) (RunGrant, error) {
	var answer RunGrant

	target := p.runGrants(workspace) + "/" + grant.String() + "/revoke"
	err := p.send(ctx, http.MethodPost, target, accessToken, nil, http.StatusOK, &answer)

	return answer, err
}

func (p *Person) send(ctx context.Context, method, target, accessToken string, body []byte, want int, out any) error {
	if accessToken == "" {
		return errors.New("accountapi: run grants need the person's access token")
	}

	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return err
	}

	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Accept", "application/json")

	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	// A run grant request is never replayed by the transport.
	request.GetBody = nil

	response, err := p.httpClient.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return ErrNoAnswer
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err = errors.Join(err, response.Body.Close()); err != nil {
		return ErrNoAnswer
	}

	switch {
	case response.StatusCode == want:
		if sonic.Unmarshal(data, out) != nil {
			return ErrNoAnswer
		}

		return nil
	case response.StatusCode >= http.StatusInternalServerError:
		return ErrNoAnswer
	}

	var problem struct {
		Code string `json:"code"`
	}

	if sonic.Unmarshal(data, &problem) != nil {
		problem.Code = ""
	}

	return &Error{Status: response.StatusCode, Code: problem.Code}
}
