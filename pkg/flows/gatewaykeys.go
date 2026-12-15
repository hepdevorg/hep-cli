package flows

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// GatewayKey is one credential's Gateway connection; the key itself is
// never answered.
type GatewayKey struct {
	Credential         string     `json:"credential"`
	Allowed            bool       `json:"allowed"`
	Status             string     `json:"status"`
	KeyHint            *string    `json:"key_hint"`
	ExpiresAt          *time.Time `json:"expires_at"`
	ConnectedBy        *string    `json:"connected_by_user_id"`
	ConnectedAt        *time.Time `json:"connected_at"`
	ReplacementPending bool       `json:"replacement_pending"`
}

// ListGatewayKeys lists the Workspace's Gateway connections (listGatewayKeys).
func (c *Client) ListGatewayKeys(ctx context.Context) ([]GatewayKey, error) {
	var v struct {
		Items []GatewayKey `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/gateway-keys", nil, &v)

	return v.Items, err
}

// GatewayConnection is one of the Workspace's provider connections in hepos
// Gateway; Credential names it in the Credential policy.
type GatewayConnection struct {
	Credential string `json:"credential"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
}

// ListGatewayConnections lists the Workspace's provider connections as an
// owner's or admin's last Gateway connect listed them (listGatewayConnections).
func (c *Client) ListGatewayConnections(ctx context.Context) ([]GatewayConnection, error) {
	var v struct {
		Items []GatewayConnection `json:"items"`
	}

	err := c.call(ctx, http.MethodGet, "/v1/gateway-connections", nil, &v)

	return v.Items, err
}

// DisconnectGatewayKey disconnects credential's Gateway key
// (disconnectGatewayKey).
func (c *Client) DisconnectGatewayKey(ctx context.Context, credential string) error {
	return c.call(ctx, http.MethodDelete, "/v1/gateway-keys/"+url.PathEscape(credential), nil, nil)
}
