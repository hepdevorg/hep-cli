// Package publish is a Go client for the Publish API. It authenticates
// with a hepf-api access token or a scoped workspace API key.
package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/bytedance/sonic"
)

const userAgent = "hepf-client"

// Client calls one hepf API. It is safe for concurrent use.
type Client struct {
	base       string
	http       *http.Client
	credential func(context.Context) (string, error)
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sends requests through h instead of http.DefaultClient.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithToken authenticates as a person: token returns a current hepf-api
// access token for each request.
func WithToken(token func(context.Context) (string, error)) Option {
	return func(c *Client) { c.credential = token }
}

// APIKeyPrefix starts every hepos scoped workspace API key.
const APIKeyPrefix = "hep_"

// ErrAPIKey refuses a key that is not a hepos scoped workspace API key (a
// retired hep-v1- key included) before it is ever sent.
var ErrAPIKey = errors.New("hepf: the API key is not a hepos scoped API key (hep_...); create one in hepos Accounts")

// WithAPIKey authenticates with a hep_ scoped workspace API key holding the
// publish grants of the calls made. Any other key fails every call with
// ErrAPIKey and is never sent.
func WithAPIKey(key string) Option {
	return func(c *Client) {
		c.credential = func(context.Context) (string, error) {
			if !strings.HasPrefix(key, APIKeyPrefix) {
				return "", ErrAPIKey
			}

			return key, nil
		}
	}
}

// New creates a client for the API at baseURL.
func New(baseURL string, opts ...Option) *Client {
	c := &Client{base: strings.TrimRight(baseURL, "/"), http: http.DefaultClient}
	for _, o := range opts {
		o(c)
	}

	return c
}

// Problem is an RFC 9457 refusal of the API.
type Problem struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
	// CurrentRevision is set on a revision_conflict.
	CurrentRevision *int `json:"current_revision"`
	// Grant is the catalog grant (publish.write) an API key lacks, set on a
	// grant_required.
	Grant string `json:"grant"`
	// Emails are the Viewer emails that name no current Member, set on a
	// viewer_not_member.
	Emails []string `json:"emails"`
}

func (p *Problem) Error() string {
	return fmt.Sprintf("hepf: %d %s", p.Status, p.Code)
}

// IsConflict reports whether err is a revision_conflict: expected_revision
// was not the Document's Current Revision, which the Problem carries.
func IsConflict(err error) bool {
	p, ok := errors.AsType[*Problem](err)

	return ok && p.Code == "revision_conflict"
}

// send performs one request; any answer of status 300 or more is a *Problem.
func (c *Client) send(
	ctx context.Context, method, path string, body io.Reader, contentType string,
) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}

	r.Header.Set("User-Agent", userAgent)

	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}

	if c.credential != nil {
		credential, err := c.credential(ctx)
		if err != nil {
			return nil, err
		}

		r.Header.Set("Authorization", "Bearer "+credential)
	}

	response, err := c.http.Do(r)
	if err != nil {
		return nil, err
	}

	if response.StatusCode < http.StatusMultipleChoices {
		return response, nil
	}

	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	err = errors.Join(err, response.Body.Close())

	p := &Problem{}
	if err != nil || sonic.ConfigStd.Unmarshal(raw, p) != nil {
		p = &Problem{}
	}

	p.Status = response.StatusCode
	if p.Title == "" {
		p.Title = http.StatusText(response.StatusCode)
	}

	return nil, p
}

// call sends in (JSON, when not nil) and decodes the answer into out.
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var (
		body        io.Reader
		contentType string
	)

	if in != nil {
		raw, err := sonic.ConfigStd.Marshal(in)
		if err != nil {
			return err
		}

		body, contentType = bytes.NewReader(raw), "application/json"
	}

	response, err := c.send(ctx, method, path, body, contentType)
	if err != nil {
		return err
	}

	return decode(response, out)
}

// decode reads a JSON answer into out and closes it.
func decode(response *http.Response, out any) error {
	err := sonic.ConfigStd.NewDecoder(response.Body).Decode(out)

	return errors.Join(err, response.Body.Close())
}

func documentPath(slug string) string { return "/v1/documents/" + url.PathEscape(slug) }
