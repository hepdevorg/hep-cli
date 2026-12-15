package byok

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const openAICallback = "http://localhost:1455/auth/callback"

// Authorization is Gateway's server-side sign-in attempt. OpenRouter headless
// workspace sign-in has no state; personal sign-ins have no attempt ID.
type Authorization struct {
	URL       string    `json:"authorization_url"`
	State     string    `json:"state"`
	AttemptID string    `json:"attempt_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Callback contains the browser result: either a code or an error, with state
// when the provider returned it.
type Callback struct {
	Code  string
	State string
	Error string
}

type consentEndpoint struct{ host, path string }

func consent(scope Scope, provider string) (consentEndpoint, error) {
	switch provider {
	case "openrouter":
		return consentEndpoint{"openrouter.ai", "/auth"}, nil
	case "huggingface":
		return consentEndpoint{"huggingface.co", "/oauth/authorize"}, nil
	case "openai":
		if scope == Personal {
			return consentEndpoint{"auth.openai.com", "/oauth/authorize"}, nil
		}
	case "anthropic":
		if scope == Personal {
			return consentEndpoint{"claude.com", "/cai/oauth/authorize"}, nil
		}
	}

	return consentEndpoint{}, errors.New("this provider does not support sign-in for this connection scope")
}

// Authorize starts a new sign-in. The name is sent only for a workspace
// connection. OpenAI uses its registered callback regardless of the caller.
func (c *Client) Authorize(
	ctx context.Context, scope Scope, provider, name, redirectURI string,
) (Authorization, error) {
	path, err := connectionsPath(scope)
	if err != nil {
		return Authorization{}, err
	}

	endpoint, err := consent(scope, provider)
	if err != nil {
		return Authorization{}, err
	}

	if provider == "openai" {
		if redirectURI != "" && redirectURI != openAICallback {
			return Authorization{}, errors.New("OpenAI sign-in requires its registered localhost callback")
		}

		redirectURI = ""
	}

	var body struct {
		Name        string `json:"name,omitempty"`
		RedirectURI string `json:"redirect_uri,omitempty"`
	}

	body.RedirectURI = redirectURI
	if scope == Workspace {
		body.Name = name
	}

	var auth Authorization
	if err := c.request(ctx, http.MethodPost, path+"/"+provider+"/authorize", body, &auth); err != nil {
		return Authorization{}, err
	}

	return endpoint.validate(auth, scope, scope == Workspace && provider == "openrouter" && redirectURI == "")
}

func (endpoint consentEndpoint) validate(auth Authorization, scope Scope, headless bool) (Authorization, error) {
	u, err := url.Parse(auth.URL)
	if err != nil || u.Scheme != "https" || u.Host != endpoint.host || u.Path != endpoint.path || u.User != nil ||
		u.RawPath != "" || strings.Contains(auth.URL, "#") || auth.ExpiresAt.IsZero() {
		return Authorization{}, errInvalidResponse
	}

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query["state"]) > 1 {
		return Authorization{}, errInvalidResponse
	}

	state := query.Get("state")
	if scope == Workspace {
		if auth.AttemptID == "" || (!headless && state == "") {
			return Authorization{}, errInvalidResponse
		}

		auth.State = state
	} else if auth.State == "" || auth.State != state {
		return Authorization{}, errInvalidResponse
	}

	return auth, nil
}

// Complete submits the provider callback to the same Gateway connection scope
// and provider used to start the attempt; it never calls the provider itself.
func (c *Client) Complete(
	ctx context.Context, scope Scope, provider string, auth Authorization, result Callback,
) (Connection, error) {
	path, err := connectionsPath(scope)
	if err != nil {
		return Connection{}, err
	}

	if _, err := consent(scope, provider); err != nil {
		return Connection{}, err
	}

	if (result.Code == "") == (result.Error == "") {
		return Connection{}, errors.New("provider callback must contain either a code or an error")
	}

	headless := scope == Workspace && provider == "openrouter" && auth.State == "" && result.Error == ""
	if result.State != auth.State || (!headless && result.State == "") {
		return Connection{}, errors.New("provider callback state does not match the Gateway sign-in attempt")
	}

	var body struct {
		AttemptID string `json:"attempt_id,omitempty"`
		State     string `json:"state,omitempty"`
		Code      string `json:"code,omitempty"`
		Error     string `json:"error,omitempty"`
	}

	if scope == Workspace {
		if auth.AttemptID == "" {
			return Connection{}, errors.New("workspace sign-in attempt ID is required")
		}

		body.AttemptID = auth.AttemptID
	}

	body.State, body.Code, body.Error = result.State, result.Code, result.Error

	return c.updateConnection(ctx, scope, path+"/"+provider+"/callback", body)
}
