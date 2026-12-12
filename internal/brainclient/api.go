package brainclient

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
	idPattern           = `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`
	repositoryIDPattern = `[1-9][0-9]{0,17}`
)

var (
	idRE    = regexp.MustCompile(`^` + idPattern + `$`)
	scopeRE = regexp.MustCompile(
		`^/(?:me|company|(?:divisions|teams|projects|people)/[A-Za-z0-9._-]+|repos/[A-Za-z0-9._-]+/[A-Za-z0-9._-]+)$`,
	)
)

// ValidID reports whether id is a canonical UUID path segment.
func ValidID(id string) bool { return idRE.MatchString(id) }

// ValidScope reports whether path has the shape of a scope root.
func ValidScope(path string) bool { return ValidPath(path) && scopeRE.MatchString(path) }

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
	route(http.MethodGet, `health`, http.StatusOK, false, "limit", "cursor", "filter"),
	route(http.MethodPost, `imports`, http.StatusCreated, true),
	route(http.MethodGet, `imports`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `resolve`, http.StatusOK, false, "repository", "path", "language", "as_of"),
	route(http.MethodPost, `render`, http.StatusOK, true),
	route(http.MethodGet, `approval-policy`, http.StatusOK, false),
	route(http.MethodPut, `approval-policy`, http.StatusNoContent, true),
	route(http.MethodGet, `proposals`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `proposals/`+idPattern, http.StatusOK, false),
	route(http.MethodPost, `proposals/`+idPattern+`:(?:approve|reject|withdraw)`, http.StatusOK, false),
	route(http.MethodGet, `vault/[A-Za-z0-9._/-]+`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `items/`+idPattern, http.StatusOK, false, "as_of"),
	route(http.MethodGet, `items/`+idPattern+`/(?:revisions|backlinks)`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodGet, `items/`+idPattern+`/revisions/[1-9][0-9]*`, http.StatusOK, false),
	route(http.MethodGet, `scopes`, http.StatusOK, false, "limit", "cursor"),
	route(http.MethodPost, `scopes`, http.StatusCreated, true),
	route(http.MethodPut, `scopes/[A-Za-z0-9._/-]+/members/`+idPattern, http.StatusNoContent, true),
	route(http.MethodDelete, `scopes/[A-Za-z0-9._/-]+/members/`+idPattern, http.StatusNoContent, false),
	route(http.MethodPost, `scopes/[A-Za-z0-9._/-]+/(?:links|grants)`, http.StatusNoContent, true),
	route(http.MethodDelete, `scopes/[A-Za-z0-9._/-]+/links`, http.StatusNoContent, false, "rel", "to"),
	route(http.MethodDelete, `scopes/[A-Za-z0-9._/-]+/grants`, http.StatusNoContent, false, "grantee"),
	route(http.MethodPut, `repositories/`+repositoryIDPattern+`/exports/`+idPattern, http.StatusNoContent, true),
	route(http.MethodDelete, `repositories/`+repositoryIDPattern+`/exports/`+idPattern, http.StatusNoContent, false),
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

		if control, ok := strings.CutPrefix(path, "/v1/scopes/"); ok {
			split := strings.LastIndexByte(control, '/')
			if ValidID(control[split+1:]) {
				split = strings.LastIndex(control, "/members/")
			}

			scope := control[:split]
			if !ValidScope("/" + scope) {
				return Endpoint{}, false
			}
		}

		for key := range values {
			if !slices.Contains(candidate.query, key) {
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

// NeedsBody reports whether the operation accepts and requires a JSON body.
func (e Endpoint) NeedsBody() bool { return e.route.body }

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
	if endpoint.NeedsBody() {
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
