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

	body, status, err := s.dataRead(ctx, profile, path, token)
	if err != nil || status != http.StatusOK {
		return uuid.Nil, status, err
	}

	var identity struct {
		Workspace uuid.UUID `json:"workspace_id"`
	}
	if sonic.Unmarshal(body, &identity) != nil {
		return uuid.Nil, status, errors.New("invalid Gateway identity response")
	}

	return identity.Workspace, status, nil
}

// dataRead is one GET of the Gateway's data API. The body is nil unless the
// status is 200. The caller bounds the context.
func (s *Service) dataRead(ctx context.Context, profile Profile, path, token string) ([]byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, profile.API()+path, nil)
	if err != nil {
		return nil, 0, err
	}

	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Cache-Control", "no-store")

	response, err := s.HTTP.Do(request)
	if err != nil {
		return nil, 0, err
	}

	if response.StatusCode != http.StatusOK {
		return nil, response.StatusCode, response.Body.Close()
	}

	// A year of days is about 60 KB.
	const limit = 512 << 10

	body, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, 0, err
	}

	if len(body) > limit {
		return nil, response.StatusCode, errors.New("the Gateway response is too large")
	}

	return body, response.StatusCode, nil
}
