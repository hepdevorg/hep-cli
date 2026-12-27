// Package keyrequest asks hepos Accounts for a key request link: a page that
// opens "Create API key" with permissions already chosen and shows which key
// or sign-in asked for them.
package keyrequest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"

	"github.com/hepdevorg/hep-cli/pkg/accounts"
)

// MaxPermissions is how many permissions one request can name.
const MaxPermissions = 64

// Problem codes of Create, besides accounts.InvalidToken,
// accounts.SessionEnded, accounts.RateLimited and, for a kind of credential
// that cannot ask for a link, accounts.NotInteractive.
const (
	// InvalidRequest: a permission is unknown, retired or not available to
	// keys. Nothing was created.
	InvalidRequest = "invalid_key_request"
	// WorkspaceNotFound: the person is not a member of the workspace, or the
	// key belongs to another one.
	WorkspaceNotFound = "workspace_not_found"
	// WorkspaceArchived: the workspace takes no new keys.
	WorkspaceArchived = "workspace_archived"
)

var (
	// ErrUnsupported is an Accounts older than key request links.
	ErrUnsupported = errors.New("keyrequest: this hepos Accounts does not offer key request links")
	// ErrNoAnswer is a request whose outcome is unknown: the transport failed,
	// Accounts answered 5xx, or its answer was unreadable. A request grants
	// nothing and expires by itself, so asking again is safe.
	ErrNoAnswer = errors.New("keyrequest: hepos Accounts did not answer")
)

const (
	maxAnswer      = 64 << 10
	defaultTimeout = 10 * time.Second
)

// Request is what a link asks for.
type Request struct {
	// Permissions are 1 to MaxPermissions exact permission catalog IDs, such
	// as "gateway.read".
	Permissions []string
	// WorkspaceID is required with a person's sign-in. With a scoped key,
	// uuid.Nil means the key's own workspace.
	WorkspaceID uuid.UUID
}

// Link is a created key request.
type Link struct {
	ID uuid.UUID `json:"id"`
	// URL is the page that opens the request, for a member of its workspace.
	URL string `json:"url"`
	// ExpiresAt is when URL stops opening.
	ExpiresAt time.Time `json:"expires_at"`
}

// Client asks one Accounts API for links. It is safe for concurrent use.
type Client struct {
	target     string
	httpClient http.Client
}

// New is the client of the Accounts API at the origin baseURL. A nil
// httpClient has a 10-second timeout. Redirects are never followed.
func New(baseURL string, httpClient *http.Client) *Client {
	c := &Client{target: strings.TrimRight(baseURL, "/") + "/v1/key-requests"}
	if httpClient != nil {
		c.httpClient = *httpClient
	} else {
		c.httpClient.Timeout = defaultTimeout
	}

	c.httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return c
}

// Create asks for a link with credential: a scoped workspace key, or the hep
// device client's accounts.AccountAudience token. The page names the
// credential as the one asking. A refusal is an *accounts.Error.
func (c *Client) Create(ctx context.Context, credential string, r Request) (Link, error) {
	if credential == "" {
		return Link{}, errors.New("keyrequest: Create needs a credential")
	}

	payload := struct {
		Permissions []string `json:"permissions"`
		WorkspaceID string   `json:"workspace_id,omitempty"`
	}{Permissions: r.Permissions}
	if r.WorkspaceID != uuid.Nil {
		payload.WorkspaceID = r.WorkspaceID.String()
	}

	body, err := sonic.Marshal(payload)
	if err != nil {
		return Link{}, err
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.target, bytes.NewReader(body))
	if err != nil {
		return Link{}, err
	}

	request.Header.Set("Authorization", "Bearer "+credential)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")

	response, err := c.httpClient.Do(request)
	if err != nil {
		return Link{}, noAnswer(ctx)
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err = errors.Join(err, response.Body.Close()); err != nil {
		return Link{}, noAnswer(ctx)
	}

	if response.StatusCode != http.StatusCreated {
		return Link{}, refusal(response, data)
	}

	var link Link
	if sonic.Unmarshal(data, &link) != nil || link.ID == uuid.Nil || link.ExpiresAt.IsZero() || !openable(link.URL) {
		return Link{}, ErrNoAnswer
	}

	return link, nil
}

func noAnswer(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	return ErrNoAnswer
}

func refusal(response *http.Response, body []byte) error {
	var problem struct {
		Code string `json:"code"`
	}

	if sonic.Unmarshal(body, &problem) != nil {
		problem.Code = ""
	}

	switch {
	case response.StatusCode >= http.StatusInternalServerError:
		return ErrNoAnswer
	case problem.Code == "" &&
		(response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed):
		// Accounts answers an unknown route without a code.
		return ErrUnsupported
	}

	seconds, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err != nil || seconds < 0 {
		seconds = 0
	}

	return &accounts.Error{
		Status: response.StatusCode, Code: problem.Code, RetryAfter: time.Duration(seconds) * time.Second,
	}
}

// openable reports an address that is safe to show and open: https, or http
// on a loopback host, without credentials.
func openable(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.User != nil || u.String() != address {
		return false
	}

	host := u.Hostname()
	ip := net.ParseIP(host)

	return u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || ip != nil && ip.IsLoopback())
}
