// Package flows is a Go client for the Flows REST API. It authenticates
// with a hepw-api access token or a scoped workspace API key.
package flows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bytedance/sonic"
)

const userAgent = "hepflows-client"

// Client calls one Flows API. It is safe for concurrent use.
type Client struct {
	base       string
	http       *http.Client
	credential func(context.Context) (string, error)
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient sends requests through h instead of http.DefaultClient.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// WithToken authenticates as a person: token returns a current hepw-api
// access token for each request.
func WithToken(token func(context.Context) (string, error)) Option {
	return func(c *Client) { c.credential = token }
}

// WithAPIKey authenticates with a scoped workspace API key. The key
// must have the Flows grant required by each operation.
func WithAPIKey(key string) Option {
	return func(c *Client) { c.credential = func(context.Context) (string, error) { return key, nil } }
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
	// Grant is the catalog grant a scoped key lacks, on grant_required.
	Grant string `json:"grant,omitempty"`
	// raw is the problem document, for DetailsOf.
	raw []byte
}

func (p *Problem) Error() string {
	return fmt.Sprintf("hepflows: %d %s", p.Status, p.Code)
}

// IsCode reports whether err is a Problem with code.
func IsCode(err error, code string) bool {
	p, ok := errors.AsType[*Problem](err)

	return ok && p.Code == code
}

// send performs one request; any answer of status 300 or more is a *Problem.
func (c *Client) send(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	r, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}

	r.Header.Set("User-Agent", userAgent)

	if body != nil {
		r.Header.Set("Content-Type", "application/json")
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

	p.Status, p.raw = response.StatusCode, raw
	if p.Title == "" {
		p.Title = http.StatusText(response.StatusCode)
	}

	return nil, p
}

// call sends in (JSON, when not nil) and decodes the answer into out (when
// not nil).
func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader

	if in != nil {
		raw, err := sonic.ConfigStd.Marshal(in)
		if err != nil {
			return err
		}

		body = bytes.NewReader(raw)
	}

	response, err := c.send(ctx, method, path, body)
	if err != nil {
		return err
	}

	if out == nil {
		_, err = io.Copy(io.Discard, response.Body)

		return errors.Join(err, response.Body.Close())
	}

	err = sonic.ConfigStd.NewDecoder(response.Body).Decode(out)

	return errors.Join(err, response.Body.Close())
}
