package brain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
)

const (
	idPattern          = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`
	projectSlugPattern = `[a-z0-9][a-z0-9-]{0,62}`
	scopePattern       = `(?:me|company|(?:divisions|teams|projects|people)/` + projectSlugPattern + `)`
)

var (
	idRE          = regexp.MustCompile(`^` + idPattern + `$`)
	projectSlugRE = regexp.MustCompile(`^` + projectSlugPattern + `$`)
	scopeRE       = regexp.MustCompile(`^/` + scopePattern + `$`)
	vaultRE       = regexp.MustCompile(`^/` + scopePattern + `(?:/|$)`)
)

// ValidVaultPath reports whether path is a vault path Brain can have: a
// ValidPath under a scope, such as /me/learnings/note.md.
func ValidVaultPath(path string) bool { return ValidPath(path) && vaultRE.MatchString(path) }

// ValidID reports whether id is a canonical UUID path segment.
func ValidID(id string) bool { return idRE.MatchString(id) }

// ValidProjectSlug reports whether slug is a canonical, bare project name.
func ValidProjectSlug(slug string) bool { return projectSlugRE.MatchString(slug) }

// ValidScope reports whether path has the shape of a scope root.
func ValidScope(path string) bool { return scopeRE.MatchString(path) }

func validProposalState(state string) bool {
	return state == "pending" || state == "accepted" || state == "rejected" || state == "withdrawn"
}

type apiRoute struct {
	method string
	path   *regexp.Regexp
	query  []string
	body   bool
	status int
}

func route(method, pattern string, status int, body bool, query ...string) apiRoute {
	return apiRoute{method, regexp.MustCompile(`^/v1/` + pattern + `$`), query, body, status}
}

// Only these JSON operations are exposed. Credential issuance and item
// lifecycle operations are deliberately not part of this surface.
var apiRoutes = []apiRoute{
	route(http.MethodGet, `workspace`, http.StatusOK, false),
	route(http.MethodPost, `context:assemble`, http.StatusOK, true),
	route(http.MethodPost, `search`, http.StatusOK, true),
	route(http.MethodPost, `related`, http.StatusOK, true),
	route(http.MethodPost, `(?:compare|activity|revert-preview)`, http.StatusOK, true),
	route(http.MethodPost, `(?:capture|attest|challenge|findings|resolve-objection)`, http.StatusOK, true),
	route(http.MethodGet, `health`, http.StatusOK, false, "limit", "cursor", "filter"),
	route(http.MethodPost, `imports`, http.StatusCreated, true),
	route(http.MethodGet, `imports`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `resolve`, http.StatusOK, false, "project", "path", "language", "as_of"),
	route(http.MethodPost, `render`, http.StatusOK, true),
	route(
		http.MethodPost,
		`dream-(?:policy|history|review|review-reason|run|stop|queue|estimate|series|defaults)`,
		http.StatusOK,
		true,
	),
	route(http.MethodGet, `proposals`, http.StatusOK, false, "limit", "cursor", "action"),
	route(http.MethodGet, `waiting`, http.StatusOK, false, "action", "kind", "scope_ids", "pending", "sort", "after_id",
		"facets", "limit", "cursor"),
	route(http.MethodGet, `waiting/count`, http.StatusOK, false),
	route(http.MethodPost, `proposals`, http.StatusAccepted, true),
	route(http.MethodPost, `evidence`, http.StatusOK, true),
	route(http.MethodPost, `proposals/`+idPattern+`:comment`, http.StatusOK, true),
	route(http.MethodGet, `proposals/`+idPattern, http.StatusOK, false),
	route(http.MethodPost, `proposals/`+idPattern+`:withdraw`, http.StatusOK, false),
	route(http.MethodGet, `vault/`+scopePattern+`(?:/[A-Za-z0-9._/-]*)?`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `items/`+idPattern, http.StatusOK, false, "as_of"),
	route(http.MethodGet, `items/`+idPattern+`/(?:revisions|backlinks)`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `items/`+idPattern+`/revisions/[1-9][0-9]*`, http.StatusOK, false),
	route(http.MethodGet, `categories`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `scopes`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodPost, `scopes`, http.StatusCreated, true),
	route(http.MethodPut, `scopes/`+scopePattern+`/members/`+idPattern, http.StatusNoContent, true),
	route(http.MethodDelete, `scopes/`+scopePattern+`/members/`+idPattern, http.StatusNoContent, false),
	route(http.MethodPost, `scopes/`+scopePattern+`/(?:links|grants)`, http.StatusNoContent, true),
	route(http.MethodDelete, `scopes/`+scopePattern+`/links`, http.StatusNoContent, false, "rel", "to"),
	route(http.MethodDelete, `scopes/`+scopePattern+`/grants`, http.StatusNoContent, false, "grantee"),
}

// Endpoint is an allowlisted method and path, including only documented query keys.
type Endpoint struct {
	method, target string
	route          apiRoute
}

// ParseEndpoint accepts an origin-relative /v1 path, never a URL or an encoded path.
func ParseEndpoint(method, target string) (Endpoint, bool) {
	path, query, _ := strings.Cut(target, "?")
	if len(path) > 640 || strings.ContainsAny(target, "#\r\n\t") {
		return Endpoint{}, false
	}

	values, err := url.ParseQuery(query)
	if err != nil {
		return Endpoint{}, false
	}

	for _, candidate := range apiRoutes {
		if method != candidate.method || !candidate.path.MatchString(path) {
			continue
		}

		if vault, ok := strings.CutPrefix(path, "/v1/vault"); ok && !ValidPath(vault) {
			return Endpoint{}, false
		}

		for key, args := range values {
			if !slices.Contains(candidate.query, key) ||
				key == "project" && (len(args) != 1 || !ValidProjectSlug(args[0])) ||
				key == "rel" && (len(args) != 1 || args[0] != "participant") ||
				(key == "to" || key == "grantee") && (len(args) != 1 || !ValidScope(args[0])) {
				return Endpoint{}, false
			}
		}

		if len(values) != 0 {
			path += "?" + values.Encode()
		}

		return Endpoint{method, path, candidate}, true
	}

	return Endpoint{}, false
}

// NeedsBody reports whether the operation requires a JSON body.
func (e Endpoint) NeedsBody() bool { return e.route.body }

// Workspace is GET /v1/workspace: the ID of the workspace the bearer is for.
func (c *Client) Workspace(ctx context.Context, bearer string) (string, error) {
	headers := http.Header{"Accept": {jsonType}}

	body, _, err := c.request(ctx, http.MethodGet, "/v1/workspace", bearer, nil, headers)
	if err != nil {
		return "", err
	}

	var workspace struct {
		ID string `json:"id"`
	}
	if sonic.Unmarshal(body, &workspace) != nil || !ValidID(workspace.ID) {
		return "", ErrResponse
	}

	return strings.ToLower(workspace.ID), nil
}

// JSONResult is an authorized JSON response and optional revision validator.
type JSONResult struct {
	Body json.RawMessage
	ETag string
}

// JSON makes an allowlisted request using the same restrictions as vault requests.
func (c *Client) JSON(ctx context.Context, bearer string, endpoint Endpoint, body []byte) (JSONResult, error) {
	if endpoint.method == "" || endpoint.NeedsBody() != (len(body) != 0) ||
		(len(body) != 0 && (len(body) > MaxDocument || !sonic.Valid(body))) {
		return JSONResult{}, ErrResponse
	}

	headers := http.Header{"Accept": {jsonType}}
	if len(body) != 0 {
		headers.Set("Content-Type", jsonType)
	}

	data, reply, status, err := c.exchange(
		ctx,
		endpoint.method,
		endpoint.target,
		bearer,
		body,
		headers,
		endpoint.route.status,
	)
	if err != nil {
		return JSONResult{}, err
	}

	if status != http.StatusNoContent && !sonic.Valid(data) {
		return JSONResult{}, ErrResponse
	}

	return JSONResult{Body: data, ETag: reply.Get("ETag")}, nil
}
