package flows

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Secret is a Workspace secret's name and timestamps; values are write-only.
type Secret struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy *string   `json:"updated_by_user_id"`
}

func secretPath(name string) string { return "/v1/secrets/" + url.PathEscape(name) }

// SecretUser is a Workflow that references a secret.
type SecretUser struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

// ListedSecret is a listed secret with the Workflows that reference it.
type ListedSecret struct {
	Secret
	Workflows []SecretUser `json:"workflows"`
}

// ListSecrets lists the Workspace's secrets (listSecrets).
func (c *Client) ListSecrets(ctx context.Context) ([]ListedSecret, error) {
	var v struct {
		Items []ListedSecret `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/secrets", nil, &v)

	return v.Items, err
}

// PutSecret sets or replaces secret name (putSecret).
func (c *Client) PutSecret(ctx context.Context, name, value string) (Secret, error) {
	var v Secret

	err := c.call(ctx, http.MethodPut, secretPath(name), map[string]string{"value": value}, &v)

	return v, err
}

// DeleteSecret deletes secret name (deleteSecret).
func (c *Client) DeleteSecret(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, secretPath(name), nil, nil)
}
