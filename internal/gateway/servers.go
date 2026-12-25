package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
)

// ServerSearch asks hepos MCP Gateway for a page of MCP servers.
type ServerSearch struct {
	Query  string
	Cursor string
	// Limit is how many servers a page has; 0 is the service's own.
	Limit int
	// Workspace leaves out the catalog servers the workspace does not offer.
	Workspace bool
}

// ServerSummary is one MCP server as it is for the person now.
type ServerSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	State       string `json:"state"`
	Next        string `json:"next"`
	// Tools is nil while the service does not know how many there are.
	Tools *int `json:"tools"`
	// URL is its page in the MCP console.
	URL      string `json:"url"`
	Official bool   `json:"official"`
}

type ServerPage struct {
	WorkspaceID string          `json:"workspace_id"`
	Servers     []ServerSummary `json:"servers"`
	NextCursor  string          `json:"next_cursor"`
	URL         string          `json:"url"`
}

var errServers = errors.New("hep cannot read the answer of hepos MCP")

// ErrServersUnreached is a request of Servers without a whole answer. It does
// not say why: that names the address, which holds what the person typed.
var ErrServersUnreached = errors.New("hep cannot reach hepos MCP")

// ServersRefused is an answer other than 200 to Servers; Code is the
// service's own name for the problem, if it gave one.
type ServersRefused struct {
	Code   string
	Status int
}

func (e *ServersRefused) Error() string {
	return "hepos MCP answered HTTP " + strconv.Itoa(e.Status)
}

const (
	// maxServers bounds an answer, which has at most 50 servers.
	maxServers = 1 << 20
	// maxServerCursor is the most bytes of a cursor the service takes.
	maxServerCursor = 2048
)

// ValidServerCursor reports whether cursor can be a ServerPage's NextCursor.
func ValidServerCursor(cursor string) bool {
	return cursor != "" && len(cursor) <= maxServerCursor && !strings.ContainsFunc(cursor, func(r rune) bool {
		return r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	})
}

// Servers reads a page of the MCP servers of session's workspace with an access
// token of that sign-in for AudienceHepm. The caller bounds the context.
func (s *Service) Servers(
	ctx context.Context, profile Profile, session *Session, token string, search ServerSearch,
) (ServerPage, error) {
	query := url.Values{}
	if search.Query != "" {
		query.Set("q", search.Query)
	}

	if search.Cursor != "" {
		query.Set("cursor", search.Cursor)
	}

	if search.Limit > 0 {
		query.Set("limit", strconv.Itoa(search.Limit))
	}

	if search.Workspace {
		query.Set("scope", "workspace")
	}

	address := profile.Hepm + "/v1/servers"
	if len(query) > 0 {
		address += "?" + query.Encode()
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return ServerPage{}, err
	}

	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/json")

	response, err := s.HTTP.Do(request)
	if err != nil {
		return ServerPage{}, ErrServersUnreached
	}

	body, readErr := io.ReadAll(io.LimitReader(response.Body, maxServers+1))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return ServerPage{}, ErrServersUnreached
	}

	if response.StatusCode != http.StatusOK {
		var problem struct {
			Code string `json:"code"`
		}

		// A proxy's answer has no code; the status is enough then.
		if sonic.Unmarshal(body, &problem) != nil {
			problem.Code = ""
		}

		return ServerPage{}, &ServersRefused{Status: response.StatusCode, Code: problem.Code}
	}

	var servers ServerPage
	if len(body) > maxServers || sonic.Unmarshal(body, &servers) != nil || servers.WorkspaceID == "" ||
		servers.Servers == nil || !profile.hepmPage(servers.URL) ||
		servers.NextCursor != "" && !ValidServerCursor(servers.NextCursor) {
		return ServerPage{}, errServers
	}

	// Another terminal switched workspaces during the read.
	if !strings.EqualFold(servers.WorkspaceID, session.Workspace) {
		return ServerPage{}, ErrSignInChanged
	}

	for i := range servers.Servers {
		if server := &servers.Servers[i]; server.ID == "" || server.Name == "" || server.State == "" ||
			!profile.hepmPage(server.URL) {
			return ServerPage{}, errServers
		}
	}

	return servers, nil
}

// hepmPage reports whether address is a page of the environment's MCP console.
// Programs open it in the person's browser, so nothing else will do.
func (p Profile) hepmPage(address string) bool {
	return strings.HasPrefix(address, p.HepmConsole+"/") &&
		!strings.ContainsFunc(address, func(r rune) bool { return r <= ' ' || r >= 0x7f })
}
