// Package accounts reads the signed-in person's workspaces and their projects
// from the Accounts API, and changes projects.
package accounts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
)

// AccountAudience is the resource a device session requests for person reads.
// The resulting bearer token grants no product access.
const AccountAudience = "hepaccount-api"

// Problem codes of the account API.
const (
	InvalidToken = "invalid_token"
	SessionEnded = "session_ended"
	RateLimited  = "rate_limited"
	// NotInteractive: this kind of credential can't make the request.
	NotInteractive = "credential_not_allowed"
)

const maxAnswer = 1 << 20

// Error is an API refusal. Code is empty if the response had no problem code.
// RetryAfter is set only by keyrequest, and 0 when the answer had none.
type Error struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("accountapi: HTTP %d", e.Status)
	}

	return fmt.Sprintf("accountapi: HTTP %d %s", e.Status, e.Code)
}

// MeProduct describes whether a product is active in a workspace.
type MeProduct struct {
	Product string `json:"product"`
	Active  bool   `json:"active"`
}

// MeWorkspace is one workspace of the signed-in person. Current marks the
// token's own workspace. Products includes inactive products in catalog order.
type MeWorkspace struct {
	WorkspaceID uuid.UUID   `json:"workspace_id"`
	Name        string      `json:"name"`
	Role        string      `json:"role"`
	Personal    bool        `json:"personal"`
	Current     bool        `json:"current"`
	Products    []MeProduct `json:"products"`
}

// PersonConfig configures access without a client credential.
type PersonConfig struct {
	// BaseURL is the Accounts API origin.
	BaseURL string
	// HTTPClient defaults to a 10-second timeout and no redirects.
	HTTPClient *http.Client
}

// Person uses the account API as the signed-in person. It is safe for concurrent use.
type Person struct {
	base          string
	workspacesURL string
	httpClient    *http.Client
}

// NewPerson validates cfg without opening a connection.
func NewPerson(cfg PersonConfig) (*Person, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Scheme != "http" && base.Scheme != "https" || base.Host == "" || base.User != nil ||
		base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("accountapi: BaseURL must be an absolute http(s) origin without credentials")
	}

	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}

	origin := strings.TrimRight(base.String(), "/")

	return &Person{base: origin, workspacesURL: origin + "/v1/me/workspaces", httpClient: cfg.HTTPClient}, nil
}

// Workspaces lists the person's unarchived workspaces, personal first, then
// by name. accessToken is the device session's AccountAudience token. Listing
// does not change the workspace selected at sign-in.
func (p *Person) Workspaces(ctx context.Context, accessToken string) ([]MeWorkspace, error) {
	if accessToken == "" {
		return nil, errors.New("accountapi: Workspaces needs the person's access token")
	}

	var answer struct {
		Workspaces []MeWorkspace `json:"workspaces"`
	}

	err := p.call(ctx, http.MethodGet, p.workspacesURL, accessToken, nil, &answer)

	return answer.Workspaces, err
}

// call sends body, when there is one, as the person and reads a successful
// answer into answer. A refusal is an *Error.
func (p *Person) call(ctx context.Context, method, address, accessToken string, body []byte, answer any) error {
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return err
	}

	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Accept", "application/json")

	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}

	response, err := p.httpClient.Do(request)
	if err != nil {
		return err
	}

	content, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err = errors.Join(err, response.Body.Close()); err != nil {
		return err
	}

	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusCreated {
		var problem struct {
			Code string `json:"code"`
		}

		if sonic.Unmarshal(content, &problem) != nil {
			problem.Code = ""
		}

		return &Error{Status: response.StatusCode, Code: problem.Code}
	}

	if sonic.Unmarshal(content, answer) != nil {
		return errors.New("accountapi: malformed answer")
	}

	return nil
}
