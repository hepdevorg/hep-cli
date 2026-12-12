package brainclient

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

var repositoryIDRE = regexp.MustCompile(`^` + repositoryIDPattern + `$`)

// ValidRepositoryID reports whether id is a stable numeric GitHub repository ID.
func ValidRepositoryID(id string) bool { return repositoryIDRE.MatchString(id) }

// RenderCredential is returned only when a render-only credential is issued.
type RenderCredential struct {
	ID        string    `json:"id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// IssueRenderCredential is intentionally not exposed through the generic JSON allowlist.
func (c *Client) IssueRenderCredential(
	ctx context.Context,
	bearer, repository string,
	expiresAt time.Time,
) (RenderCredential, error) {
	if !ValidRepositoryID(repository) {
		return RenderCredential{}, ErrResponse
	}

	body, err := sonic.Marshal(struct {
		ExpiresAt time.Time `json:"expires_at"`
	}{expiresAt})
	if err != nil {
		return RenderCredential{}, ErrResponse
	}

	headers := http.Header{"Accept": {jsonType}, "Content-Type": {jsonType}}

	data, _, _, err := c.exchange(
		ctx,
		http.MethodPost,
		"/v1/repositories/"+repository+"/render-credentials",
		bearer,
		body,
		headers,
		http.StatusCreated,
	)
	if err != nil {
		return RenderCredential{}, err
	}

	var issued RenderCredential
	if sonic.Unmarshal(data, &issued) != nil || !ValidID(issued.ID) || issued.ExpiresAt.IsZero() ||
		issued.Token == "" || issued.Token == bearer || strings.ContainsFunc(issued.Token, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return RenderCredential{}, ErrResponse
	}

	return issued, nil
}

// RevokeRenderCredential revokes a credential without returning secret material.
func (c *Client) RevokeRenderCredential(ctx context.Context, bearer, repository, id string) error {
	if !ValidRepositoryID(repository) || !ValidID(id) {
		return ErrResponse
	}

	headers := http.Header{"Accept": {jsonType}}
	_, _, _, err := c.exchange(
		ctx,
		http.MethodDelete,
		"/v1/repositories/"+repository+"/render-credentials/"+id,
		bearer,
		nil,
		headers,
		http.StatusNoContent,
	)

	return err
}
