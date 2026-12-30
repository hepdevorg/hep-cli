package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/bytedance/sonic"
)

// maxRecordedAnswer is above one stored body, of which the Gateway keeps at
// most 16 MiB, with its description.
const maxRecordedAnswer = 17 << 20

// RecordedRequest is a request that the Gateway stored because the workspace
// chose to keep its requests. Body is nil in a list.
type RecordedRequest struct {
	ID             string    `json:"request_id"`
	WorkspaceID    string    `json:"workspace_id"`
	TokenID        string    `json:"token_id"`
	SessionID      string    `json:"session_id"`
	Protocol       string    `json:"protocol"`
	RequestedModel string    `json:"requested_model"`
	CreatedAt      time.Time `json:"created_at"`
	// Changed is set when a secret in Body is masked or the Gateway had shortened
	// it. Otherwise it is the JSON the client sent, without harness_context.
	Changed   bool            `json:"changed"`
	BodyBytes int64           `json:"body_bytes"`
	Body      json.RawMessage `json:"body,omitempty"`
}

// RecordedRequests is one page, newest first. NextCursor is empty on the last.
type RecordedRequests struct {
	Data       []RecordedRequest `json:"data"`
	NextCursor string            `json:"next_cursor,omitempty"`
}

// RecordedRequestsQuery selects a page.
type RecordedRequestsQuery struct {
	SessionID, Cursor string
	Limit             int
}

// RecordedRefused is a Gateway answer other than 200 about stored requests.
type RecordedRefused struct{ Status int }

func (e *RecordedRefused) Error() string {
	return "the Gateway answered HTTP " + strconv.Itoa(e.Status) + " for stored requests"
}

var errRecorded = errors.New("invalid Gateway response for stored requests")

// RecordedRequests lists what workspace stored, with an access token of the
// person's sign-in for AudienceBYOK, the Gateway's settings audience.
func (s *Service) RecordedRequests(
	ctx context.Context, profile Profile, workspace, token string, query RecordedRequestsQuery,
) (RecordedRequests, error) {
	values := url.Values{"limit": {strconv.Itoa(query.Limit)}}
	if query.SessionID != "" {
		values.Set("session_id", query.SessionID)
	}

	if query.Cursor != "" {
		values.Set("cursor", query.Cursor)
	}

	var page RecordedRequests
	if err := s.recorded(ctx, profile, workspace, "?"+values.Encode(), token, &page); err != nil {
		return RecordedRequests{}, err
	}

	if page.Data == nil {
		return RecordedRequests{}, errRecorded
	}

	return page, nil
}

// RecordedRequest reads one stored request with its body. The Gateway audits it.
func (s *Service) RecordedRequest(
	ctx context.Context, profile Profile, workspace, token, id string,
) (RecordedRequest, error) {
	var request RecordedRequest
	if err := s.recorded(ctx, profile, workspace, "/"+url.PathEscape(id), token, &request); err != nil {
		return RecordedRequest{}, err
	}

	if request.ID != id || len(request.Body) == 0 {
		return RecordedRequest{}, errRecorded
	}

	return request, nil
}

func (s *Service) recorded(ctx context.Context, profile Profile, workspace, path, token string, out any) error {
	target := profile.GatewayControl + "/workspaces/" + url.PathEscape(workspace) + "/recorded-requests" + path

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}

	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Cache-Control", "no-store")

	response, err := s.HTTP.Do(request)
	if err != nil {
		// A url.Error names the whole URL, with the session ID and cursor in it.
		if failed, ok := errors.AsType[*url.Error](err); ok {
			err = failed.Err
		}

		return fmt.Errorf("reading stored requests from the Gateway: %w", err)
	}

	if response.StatusCode != http.StatusOK {
		return errors.Join(&RecordedRefused{Status: response.StatusCode}, response.Body.Close())
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxRecordedAnswer+1))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return err
	}

	// Its own error could quote a stored body.
	if len(body) > maxRecordedAnswer || sonic.Unmarshal(body, out) != nil {
		return errRecorded
	}

	return nil
}
