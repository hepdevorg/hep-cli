// Package byok connects provider credentials to hepos Gateway without
// exchanging provider authorization codes or holding provider refresh tokens.
package byok

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

// Resource is the Accounts audience for Gateway BYOK access.
const Resource = "hepg-byok"

// Scope identifies whose provider credentials a connection uses.
type Scope string

const (
	Personal  Scope = "personal"
	Workspace Scope = "workspace"
)

const (
	personalConnections  = "/provider-connections"
	workspaceConnections = "/workspace-provider-connections"
	maxResponseBytes     = 4 << 20
	maxProblemBytes      = 16 << 10
)

var errInvalidResponse = errors.New("invalid Gateway BYOK response")

// Client calls Gateway's BYOK routes for one workspace and bearer token.
type Client struct {
	workspaceURL  string
	authorization string
	http          http.Client
}

// HTTPError reports a Gateway rejection without including its problem text.
type HTTPError struct {
	Status int
	// ProviderKeyURL is set only when Gateway confirms a new OpenRouter key
	// was not kept and supplies its validated deletion page.
	ProviderKeyURL string
}

func (e *HTTPError) Error() string {
	return "Gateway BYOK request failed (HTTP " + strconv.Itoa(e.Status) + ")"
}

// New binds a client to a Gateway control origin. Plain HTTP is accepted only
// on loopback for local development. A supplied client contributes its trusted
// transport and timeout, but not its cookie jar or redirect policy.
func New(baseURL, workspaceID, token string, httpClient *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || strings.Contains(baseURL, "#") || !validOrigin(u) {
		return nil, errors.New(
			"gateway origin must be HTTPS (or loopback HTTP) without a path, query, fragment, or credentials",
		)
	}

	if !pathSegment(workspaceID) {
		return nil, errors.New("invalid Gateway workspace ID")
	}

	if !validBearer(token) {
		return nil, errors.New("invalid Gateway bearer token")
	}

	client := &Client{
		workspaceURL:  u.Scheme + "://" + u.Host + "/workspaces/" + workspaceID,
		authorization: "Bearer " + token,
		http: http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Timeout:       2 * time.Minute,
		},
	}
	if httpClient != nil {
		client.http.Transport = httpClient.Transport
		client.http.Timeout = httpClient.Timeout
	}

	return client, nil
}

func validOrigin(u *url.URL) bool {
	if u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawPath != "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery ||
		strings.HasSuffix(u.Host, ":") {
		return false
	}

	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}

	if u.Scheme == "https" {
		return true
	}

	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
		return u.Scheme == "http"
	default:
		return false
	}
}

func pathSegment(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}

	for i := range len(value) {
		b := value[i]
		if !alphaNumeric(b) && b != '-' && b != '_' {
			return false
		}
	}

	return true
}

func alphaNumeric(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func validBearer(value string) bool {
	if value == "" {
		return false
	}

	for i := range len(value) {
		b := value[i]
		if !alphaNumeric(b) && !strings.ContainsRune("-._~+/=", rune(b)) {
			return false
		}
	}

	return true
}

func connectionsPath(scope Scope) (string, error) {
	switch scope {
	case Personal:
		return personalConnections, nil
	case Workspace:
		return workspaceConnections, nil
	default:
		return "", errors.New("invalid BYOK connection scope")
	}
}

func (c *Client) request(ctx context.Context, method, path string, body, out any) (resultErr error) {
	var reader io.Reader

	if body != nil {
		encoded, err := sonic.Marshal(body)
		if err != nil {
			return errors.New("could not encode Gateway BYOK request")
		}

		reader = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.workspaceURL+path, reader)
	if err != nil {
		return errors.New("could not construct Gateway BYOK request")
	}

	req.Header.Set("Authorization", c.authorization)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		// Credential mutations are single attempts, not replayable request bodies.
		req.GetBody = nil
	}

	res, err := c.http.Do(req)
	if err != nil {
		return safeRequestError(ctx, err, errors.New("could not reach Gateway BYOK API"))
	}
	defer func() {
		if err := res.Body.Close(); err != nil && resultErr == nil {
			resultErr = errInvalidResponse
		}
	}()

	if res.StatusCode < http.StatusOK || res.StatusCode >= http.StatusMultipleChoices {
		failure := &HTTPError{Status: res.StatusCode}
		if res.StatusCode >= http.StatusBadRequest && strings.HasSuffix(path, "/openrouter/callback") {
			failure.ProviderKeyURL = openRouterCleanupURL(res.Body)
		}

		return failure
	}

	encoded, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return safeRequestError(ctx, err, errInvalidResponse)
	}

	if len(encoded) > maxResponseBytes || sonic.ConfigStd.Unmarshal(encoded, out) != nil {
		return errInvalidResponse
	}

	return nil
}

func safeRequestError(ctx context.Context, err error, fallback error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}

	return fallback
}

func openRouterCleanupURL(body io.Reader) string {
	var problem struct {
		Code           string `json:"code"`
		ProviderKeyURL string `json:"provider_key_url"`
	}

	encoded, err := io.ReadAll(io.LimitReader(body, maxProblemBytes+1))
	if err != nil || len(encoded) > maxProblemBytes || sonic.ConfigStd.Unmarshal(encoded, &problem) != nil {
		return ""
	}

	switch problem.Code {
	case "openrouter_key_not_kept", "openrouter_account_mismatch", "connection_changed":
	default:
		return ""
	}

	digest, ok := strings.CutPrefix(problem.ProviderKeyURL, "https://openrouter.ai/keys/")
	if !ok || len(digest) != 64 {
		return ""
	}

	for i := range len(digest) {
		b := digest[i]
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return ""
		}
	}

	return problem.ProviderKeyURL
}
