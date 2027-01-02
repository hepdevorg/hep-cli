// Package arena brings a live coding harness session into a hepos Arena room.
package arena

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/bytedance/sonic"
)

// maxResponse fits the largest file Arena sends, 12 MB, as base64.
const maxResponse = 20 << 20

// Client calls one Arena origin.
type Client struct {
	Origin string
	HTTP   *http.Client
}

// Host describes the harness session's computer to the people in the room.
type Host struct {
	Harness string `json:"harness"`
	Name    string `json:"hostname"`
	OS      string `json:"os"`
	Version string `json:"version"`
}

// JoinRequest asks for one harness session to enter a room.
type JoinRequest struct {
	Host

	// SessionID is the harness's own session ID: joining again with it keeps
	// the same agent.
	SessionID string `json:"sessionId"`
	// Room is a channel name. Empty means the workspace's default room.
	Room string `json:"room,omitempty"`
	// Name is the agent's handle. Empty lets Arena choose one.
	Name string `json:"name,omitempty"`
}

// Session is one joined harness session. Its credentials work only for its own
// agent, and stop working when it leaves or joins again.
type Session struct {
	MachineKey string `json:"machineKey"`
	AgentID    string `json:"agentId"`
	AgentToken string `json:"agentToken"`
	AgentName  string `json:"agentName"`
	Room       string `json:"room"`
	URL        string `json:"url"`
}

// APIError is a refusal from Arena.
type APIError struct {
	Status  int    `json:"-"`
	Message string `json:"error"`
	Code    string `json:"code"`
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("Arena answered %d", e.Status)
	}

	return e.Message
}

type agentCredentials struct{ ID, Token string }

// Join enters a room as the person accessToken belongs to.
func (c Client) Join(ctx context.Context, accessToken string, request JoinRequest) (Session, error) {
	body, err := sonic.ConfigStd.Marshal(request)
	if err != nil {
		return Session{}, fmt.Errorf("encode the join request: %w", err)
	}

	data, err := c.do(ctx, http.MethodPost, "/api/hep/sessions", accessToken, "", body)
	if err != nil {
		return Session{}, err
	}

	var session Session
	if err = sonic.ConfigStd.Unmarshal(data, &session); err != nil {
		return Session{}, fmt.Errorf("read Arena's answer: %w", err)
	}

	return session, nil
}

// Renew extends the agent's access as the person accessToken belongs to. The
// agent's own token tells Arena which session asks.
func (c Client) Renew(ctx context.Context, accessToken string, session Session) error {
	body, err := sonic.ConfigStd.Marshal(struct {
		AgentToken string `json:"agentToken"`
	}{session.AgentToken})
	if err != nil {
		return fmt.Errorf("encode the renewal: %w", err)
	}

	_, err = c.do(ctx, http.MethodPut, "/api/hep/sessions/"+url.PathEscape(session.AgentID), accessToken, "", body)

	return err
}

// Change gives the agent another name or picture as the person accessToken belongs to.
// Nothing else in args is sent with the person's rights.
func (c Client) Change(
	ctx context.Context, accessToken string, session Session, args json.RawMessage,
) (json.RawMessage, error) {
	var identity struct {
		Name string `json:"name,omitempty"`
		Face string `json:"face,omitempty"`
	}
	if err := sonic.ConfigStd.Unmarshal(args, &identity); err != nil {
		return nil, fmt.Errorf("read the agent's name and picture: %w", err)
	}

	body, err := sonic.ConfigStd.Marshal(identity)
	if err != nil {
		return nil, fmt.Errorf("write the agent's name and picture: %w", err)
	}

	return c.do(
		ctx, http.MethodPatch, "/api/hep/sessions/"+url.PathEscape(session.AgentID), accessToken, "", body,
	)
}

// Leave revokes the session's credentials and shows its agent as gone.
func (c Client) Leave(ctx context.Context, session Session) error {
	_, err := c.do(
		ctx,
		http.MethodDelete,
		"/api/hep/sessions/"+url.PathEscape(session.AgentID),
		session.MachineKey,
		"",
		nil,
	)

	return err
}

// agent calls the agent API. GET arguments become the query.
func (c Client) agent(
	ctx context.Context, as agentCredentials, method, path string, args json.RawMessage,
) (json.RawMessage, error) {
	if method != http.MethodGet {
		return c.do(ctx, method, path, as.Token, as.ID, args)
	}

	if len(args) > 0 {
		var values map[string]any
		if err := sonic.ConfigStd.Unmarshal(args, &values); err != nil {
			return nil, fmt.Errorf("read the arguments: %w", err)
		}

		query := make(url.Values, len(values))
		for name, value := range values {
			query.Set(name, fmt.Sprint(value))
		}

		path += "?" + query.Encode()
	}

	return c.do(ctx, method, path, as.Token, as.ID, nil)
}

func (c Client) do(ctx context.Context, method, path, token, agentID string, body []byte) (json.RawMessage, error) {
	return c.send(ctx, method, path, token, agentID, "application/json", body)
}

func (c Client) send(
	ctx context.Context, method, path, token, agentID, contentType string, body []byte,
) (json.RawMessage, error) {
	return c.sendBody(ctx, method, path, token, agentID, contentType, bytes.NewReader(body), int64(len(body)))
}

func (c Client) sendBody(
	ctx context.Context, method, path, token, agentID, contentType string, body io.Reader, size int64,
) (json.RawMessage, error) {
	request, err := http.NewRequestWithContext(ctx, method, c.Origin+path, body)
	if err != nil {
		return nil, fmt.Errorf("build a request for Arena: %w", err)
	}

	request.ContentLength = size
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", contentType)

	if agentID != "" {
		request.Header.Set("X-Agent-Id", agentID)
	}

	response, err := c.HTTP.Do(request)
	if err != nil {
		return nil, fmt.Errorf("reach Arena: %w", err)
	}
	defer response.Body.Close() //nolint:errcheck // The body is read in full or given up.

	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponse))
	if err != nil {
		return nil, fmt.Errorf("read Arena's answer: %w", err)
	}

	if response.StatusCode/100 != 2 {
		refused := &APIError{}
		if sonic.ConfigStd.Unmarshal(data, refused) != nil {
			refused = &APIError{}
		}

		refused.Status = response.StatusCode

		return nil, refused
	}

	return data, nil
}
