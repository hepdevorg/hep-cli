package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
)

// WorkspaceIdentity reads only the workspace bound to this Gateway
// credential. Do not accept display claims, redirects, partial responses or
// problem bodies as identity evidence. The caller bounds the probe context.
func (s *Service) WorkspaceIdentity(ctx context.Context, profile Profile, auth, token string) (uuid.UUID, int, error) {
	path := "/session/self"
	if auth == AuthKey {
		path = "/credentials/self"
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, profile.API()+path, nil)
	if err != nil {
		return uuid.Nil, 0, err
	}

	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Cache-Control", "no-store")

	response, err := s.HTTP.Do(request)
	if err != nil {
		return uuid.Nil, 0, err
	}

	if response.StatusCode != http.StatusOK {
		return uuid.Nil, response.StatusCode, response.Body.Close()
	}

	const limit = 64 << 10

	body, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return uuid.Nil, 0, err
	}

	var identity struct {
		Workspace uuid.UUID `json:"workspace_id"`
	}
	if len(body) > limit || sonic.Unmarshal(body, &identity) != nil {
		return uuid.Nil, response.StatusCode, errors.New("invalid Gateway identity response")
	}

	return identity.Workspace, response.StatusCode, nil
}
