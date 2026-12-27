package approvals

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// MaxCapture is the largest capture Capture reads.
const MaxCapture = 10 << 20

// View is one file of a revision's evidence and the URL that shows it for a
// short time. The URL is a credential: whoever has it can open the file.
type View struct {
	Role     string `json:"role"`
	Side     string `json:"side"`
	OptionID string `json:"option_id"`
	Viewport string `json:"viewport"`
	Theme    string `json:"theme"`
	URL      string `json:"url"`
}

// Views is POST /v1/proposals/{id}/revisions/{revision}/view-urls: the
// revision's captures and mockups.
func (c *Client) Views(ctx context.Context, id, revision string) ([]View, error) {
	var answer struct {
		URLs []View `json:"urls"`
	}

	const body = "{}"

	err := c.call(ctx, requestTimeout, http.MethodPost, proposalPath(id)+"/revisions/"+url.PathEscape(revision)+
		"/view-urls", nil, strings.NewReader(body), int64(len(body)), "application/json", &answer)

	return answer.URLs, err
}

// Capture downloads the PNG a View shows. It sends no credential: the URL is
// one, so no error names it.
func (c *Client) Capture(ctx context.Context, view View) ([]byte, error) {
	target, err := url.Parse(view.URL)
	if err != nil || target.Scheme != "https" {
		return nil, errors.New("hepos Approvals gave no address for the capture")
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), http.NoBody)
	if err != nil {
		return nil, errors.New("hepos Approvals gave no address for the capture")
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download the capture: %w", unwrapURL(err))
	}

	data, readErr := io.ReadAll(io.LimitReader(response.Body, MaxCapture+1))
	if err = errors.Join(readErr, response.Body.Close()); err != nil {
		return nil, fmt.Errorf("download the capture: %w", err)
	}

	switch {
	case response.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("download the capture: status %d", response.StatusCode)
	case len(data) > MaxCapture:
		return nil, errors.New("the capture is larger than 10 MB")
	case !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return nil, errors.New("the capture is not a PNG")
	}

	return data, nil
}
