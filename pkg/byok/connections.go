package byok

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Option describes a provider and which connection method and owner it accepts.
type Option struct {
	Provider    string `json:"provider"`
	DisplayName string `json:"display_name"`
	Connect     string `json:"connect"`
	KeyOwner    string `json:"key_owner"`
}

// Connection contains displayable metadata, never a provider credential.
// The run grant fields of a personal listing are passed through as Gateway
// sent them (absent stays absent, null stays null).
type Connection struct {
	ID                  string          `json:"id"`
	Provider            string          `json:"provider"`
	Name                string          `json:"name"`
	Status              string          `json:"status"`
	Source              string          `json:"source"`
	RunGrantEligible    json.RawMessage `json:"run_grant_eligible,omitempty"`
	IneligibleReason    json.RawMessage `json:"ineligible_reason,omitempty"`
	OutputLimitEnforced json.RawMessage `json:"output_limit_enforced,omitempty"`
}

// Subscription is a personal provider sign-in and whether the caller can start it.
type Subscription struct {
	Provider string
	Allowed  bool
}

type connectionResponse struct {
	Connection
	Revoked bool `json:"revoked"`
	Retired bool `json:"retired"`
}

func (r connectionResponse) normalized(scope Scope) Connection {
	out := r.Connection

	if scope == Personal {
		switch {
		case r.Revoked:
			out.Status = "revoked"
		case r.Retired:
			out.Status = "retired"
		}

		// Personal connection metadata has no source field. All personal
		// providers sign in except custom providers, which take a pasted key.
		if customProvider(out.Provider) {
			out.Source = "key"
		} else {
			out.Source = "oauth"
		}
	}

	return out
}

func customProvider(provider string) bool {
	return strings.HasPrefix(provider, "custom-")
}

func list[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	var out struct {
		Data []T `json:"data"`
	}

	if err := c.request(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}

	if out.Data == nil {
		return nil, errInvalidResponse
	}

	return out.Data, nil
}

// Options lists the provider options visible to this workspace member.
func (c *Client) Options(ctx context.Context) ([]Option, error) {
	return list[Option](ctx, c, "/workspace-provider-options")
}

// Connections lists either the member's own connections or the workspace's
// shared connections. The Gateway enforces the role for the latter.
func (c *Client) Connections(ctx context.Context, scope Scope) ([]Connection, error) {
	path, err := connectionsPath(scope)
	if err != nil {
		return nil, err
	}

	rows, err := list[connectionResponse](ctx, c, path)
	if err != nil {
		return nil, err
	}

	out := make([]Connection, len(rows))
	for i, row := range rows {
		out[i] = row.normalized(scope)
	}

	return out, nil
}

// Subscriptions lists personal sign-ins with the provider ID used by Authorize.
// A sign-in is allowed only when the workspace allows it and Gateway serves it
// to this member in the current deployment.
func (c *Client) Subscriptions(ctx context.Context) ([]Subscription, error) {
	type setting struct {
		Subscription string `json:"subscription"`
		Allowed      bool   `json:"allowed"`
		Available    bool   `json:"available"`
	}

	rows, err := list[setting](ctx, c, "/personal-subscriptions")
	if err != nil {
		return nil, err
	}

	out := make([]Subscription, len(rows))
	for i, row := range rows {
		provider := row.Subscription
		switch provider {
		case "openai_chatgpt":
			provider = "openai"
		case "anthropic_subscription":
			provider = "anthropic"
		}

		out[i] = Subscription{Provider: provider, Allowed: row.Allowed && row.Available}
	}

	return out, nil
}

// SetAPIKey adds or replaces a credential. Personal keys are only available
// for custom providers. To rotate a workspace key, supply its connection ID;
// that route replaces only the key and preserves the existing settings.
func (c *Client) SetAPIKey(
	ctx context.Context, scope Scope, provider, name, connectionID, key string, settings, parameters map[string]string,
) (Connection, error) {
	path, err := connectionsPath(scope)
	if err != nil {
		return Connection{}, err
	}

	if !pathSegment(provider) || (connectionID != "" && !pathSegment(connectionID)) {
		return Connection{}, errors.New("invalid BYOK provider or connection ID")
	}

	if key == "" {
		return Connection{}, errors.New("provider API key is required")
	}

	if scope == Personal {
		if !customProvider(provider) || len(settings) != 0 {
			return Connection{}, errors.New(
				"personal API keys require a custom provider and take no connection settings",
			)
		}

		body := struct {
			Provider     string            `json:"provider"`
			APIKey       string            `json:"api_key"`
			Parameters   map[string]string `json:"parameters,omitempty"`
			ConnectionID string            `json:"connection_id,omitempty"`
		}{provider, key, parameters, connectionID}

		return c.updateConnection(ctx, scope, path+"/custom-keys", body)
	}

	if provider == "openrouter" || provider == "huggingface" {
		return Connection{}, errors.New("this provider can only be connected by signing in")
	}

	if connectionID != "" {
		if len(settings) != 0 || len(parameters) != 0 {
			return Connection{}, errors.New("workspace key rotation cannot change connection settings or parameters")
		}

		body := struct {
			APIKey string `json:"api_key"`
		}{key}

		return c.updateConnection(ctx, scope, path+"/"+connectionID+"/rotate", body)
	}

	body := struct {
		Provider   string            `json:"provider"`
		Name       string            `json:"name"`
		APIKey     string            `json:"api_key"`
		Settings   map[string]string `json:"settings,omitempty"`
		Parameters map[string]string `json:"parameters,omitempty"`
	}{provider, name, key, settings, parameters}

	return c.updateConnection(ctx, scope, path, body)
}

func (c *Client) updateConnection(ctx context.Context, scope Scope, path string, body any) (Connection, error) {
	var out connectionResponse

	if err := c.request(ctx, http.MethodPost, path, body, &out); err != nil {
		return Connection{}, err
	}

	if out.ID == "" || out.Provider == "" {
		return Connection{}, errInvalidResponse
	}

	return out.normalized(scope), nil
}
