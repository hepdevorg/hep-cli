package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// MaxPublicationBytes matches the Registry API's 1 MiB limit, including the
// JSON envelope and base64 file contents.
const MaxPublicationBytes = 1 << 20

// Publication is the receipt for a recorded snapshot. The nested Registry
// DTOs travel intact in JSON output, including the commit's policy reasons.
type Publication struct {
	Source      json.RawMessage `json:"source"`
	Commit      json.RawMessage `json:"commit"`
	PublisherID string          `json:"publisher_id"`
	Version     string          `json:"version"`
	GitURL      string          `json:"git_url"`
}

// Publish sends a snapshot exactly once with a person's access token. It
// neither uses the catalogue's credential callback nor follows redirects.
func (c *Client) Publish(ctx context.Context, snapshot []byte, token string) (*Publication, error) {
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, c.API+"/v1/sources/publish", bytes.NewReader(snapshot),
	)
	if err != nil {
		return nil, exit.New(exit.Failure, "cannot build the Registry publish request")
	}

	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)

	client := *c.HTTP
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := client.Do(req)
	if err != nil {
		return nil, exit.New(exit.Failure, "could not confirm publication with the Registry")
	}
	defer resp.Body.Close() //nolint:errcheck // read-only response body.

	switch resp.StatusCode {
	case http.StatusCreated:
		// The only success status for this write.
	case http.StatusUnauthorized:
		return nil, exit.New(exit.Auth, "the Registry refused hep's access token (HTTP 401); "+c.Remedy)
	case http.StatusForbidden:
		return nil, exit.New(exit.Auth,
			"the Registry denied publication (HTTP 403); use a workspace owner or admin sign-in")
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return nil, exit.New(exit.Usage, fmt.Sprintf("the Registry rejected the snapshot (HTTP %d)", resp.StatusCode))
	case http.StatusConflict:
		return nil, exit.New(exit.Conflict,
			"the Registry version already exists (HTTP 409); published versions cannot change")
	case http.StatusNotFound:
		return nil, exit.New(exit.NotFound, "Registry publication is not available at this endpoint (HTTP 404)")
	default:
		return nil, exit.New(exit.Failure,
			fmt.Sprintf("could not confirm publication with the Registry (HTTP %d)", resp.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
	if err != nil || len(body) > maxPage {
		return nil, exit.New(exit.Failure, "cannot read the Registry publication receipt")
	}

	var receipt Publication
	if err = sonic.Unmarshal(body, &receipt); err != nil ||
		len(receipt.Source) == 0 || len(receipt.Commit) == 0 ||
		receipt.PublisherID == "" || receipt.Version == "" || receipt.GitURL == "" {
		return nil, exit.New(exit.Failure, "invalid Registry publication receipt")
	}

	return &receipt, nil
}
