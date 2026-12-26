// Package brain implements Brain's authenticated HTTP operations.
package brain

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
)

const (
	markdown = "text/markdown"
	jsonType = "application/json"
	// MaxDocument is the vault listener's request body limit.
	MaxDocument = 1 << 20
	maxJSON     = 4 << 20
)

var (
	ErrResponse  = errors.New("unreadable response from Brain")
	ErrTransport = errors.New("could not reach Brain")
)

// Problem contains only fields used by callers to classify a refused request.
// Error never includes strings provided by the server.
type Problem struct {
	Status int    `json:"-"`
	Code   string `json:"code"`
	// Withdrawn is the entry a `withdrawn` refusal names, unvalidated; Brain's
	// detail text is never kept.
	Withdrawn *ProblemEntry `json:"-"`
	// Entries are the entries a `revision_required` or `stale_revision` refusal
	// names, unvalidated; EntriesUnlisted counts those past maxProblemEntries.
	Entries         []ProblemEntry `json:"-"`
	EntriesUnlisted int            `json:"-"`
	// Files are the file names a `file_taken` refusal names, unvalidated;
	// FilesUnlisted counts those past maxTakenFiles.
	Files         []TakenFile `json:"-"`
	FilesUnlisted int         `json:"-"`
	// Fields are the fields a refusal names, such as "enforcement" or
	// "evidence[0].ref", plain names only; Brain's messages are never kept.
	Fields []string `json:"-"`
	// Rejected is the decision a `rejected` refusal names, unvalidated.
	Rejected *Rejection `json:"-"`
	// Detail and Reasons are Brain's words on why, as it sent them: untrusted
	// text for a caller to make safe before showing it, never in Error.
	Detail  string          `json:"-"`
	Reasons []ProblemReason `json:"-"`
}

// ProblemReason is a field a refusal names and Brain's words on it, as sent.
type ProblemReason struct {
	Field   string
	Message string
}

// Rejection is a person's decision to turn an entry down, as Brain sent it.
type Rejection struct {
	ID     string `json:"id"`
	Path   string `json:"path,omitempty"`
	ByRole string `json:"by_role"`
	At     string `json:"at"`
	Reason string `json:"reason"`
}

// maxProblemFields bounds how many refused fields hep names.
const maxProblemFields = 16

// problemField is a field name hep can show: a frontmatter key or a request
// field such as evidence[0].ref.
var problemField = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\[\]-]{0,79}$`)

// TakenFile is a file name another entry has, as Brain sent it. Entry is that
// entry's path, absent when the caller can't read it; Planned means a pending
// change to it adds the file.
type TakenFile struct {
	Path    string `json:"path"`
	Entry   string `json:"entry"`
	Planned bool   `json:"planned"`
}

// maxTakenFiles bounds how many taken files hep names: an entry names at most
// 32 files.
const maxTakenFiles = 32

// maxProblemEntries bounds how many entries of a refused import hep names.
const maxProblemEntries = 50

// ProblemEntry is an entry a refusal names, as Brain sent it.
type ProblemEntry struct {
	ItemID   string `json:"item_id"`
	Path     string `json:"path"`
	Revision int64  `json:"revision"`
	State    string `json:"state"`
}

func (*Problem) Error() string { return "Brain refused the request" }

// Client talks to one configured Brain API origin. It does not follow redirects
// or share a cookie jar.
type Client struct {
	origin string
	http   http.Client
}

// New uses a compiled or validated origin, without a trailing slash.
func New(origin string) *Client {
	return &Client{
		origin: origin,
		http: http.Client{
			Timeout:       20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Entry is one item or directory the caller can read.
type Entry struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Path  string `json:"path"`
	ID    string `json:"id,omitempty"`
	Kind  string `json:"kind,omitempty"`
	State string `json:"state,omitempty"`
	Title string `json:"title,omitempty"`
}

// Page is one page of readable directory entries, in server order.
type Page struct {
	Entries    []Entry `json:"entries"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

func cursorQuery(cursor string) string {
	if cursor == "" {
		return ""
	}

	return "?cursor=" + url.QueryEscape(cursor)
}

// List obtains one directory page. Directory paths end with a slash.
func (c *Client) List(ctx context.Context, bearer, path, cursor string) (Page, error) {
	headers := http.Header{"Accept": {jsonType}}

	body, _, err := c.vaultRequest(ctx, http.MethodGet, path, cursorQuery(cursor), bearer, nil, headers)
	if err != nil {
		return Page{}, err
	}

	var page Page
	if sonic.Unmarshal(body, &page) != nil || page.Entries == nil {
		return Page{}, ErrResponse
	}

	return page, nil
}

// CategoryPage lists distinct categories on readable items, in server order.
type CategoryPage struct {
	Categories []string `json:"categories"`
	NextCursor string   `json:"next_cursor,omitempty"`
}

// ListCategories reads one page. Pass an empty cursor for the first page.
func (c *Client) ListCategories(ctx context.Context, bearer, cursor string) (CategoryPage, error) {
	headers := http.Header{"Accept": {jsonType}}

	body, _, err := c.request(ctx, http.MethodGet, "/v1/categories"+cursorQuery(cursor), bearer, nil, headers)
	if err != nil {
		return CategoryPage{}, err
	}

	var page CategoryPage
	if sonic.Unmarshal(body, &page) != nil || page.Categories == nil || slices.Contains(page.Categories, "") {
		return CategoryPage{}, ErrResponse
	}

	return page, nil
}

// Document is canonical Markdown and its revision validator.
type Document struct {
	Markdown []byte
	ETag     string
}

// Get reads the canonical Markdown without normalizing it.
func (c *Client) Get(ctx context.Context, bearer, path string) (Document, error) {
	headers := http.Header{"Accept": {markdown}}

	body, reply, err := c.vaultRequest(ctx, http.MethodGet, path, "", bearer, nil, headers)
	if err != nil {
		return Document{}, err
	}

	return Document{Markdown: body, ETag: reply.Get("ETag")}, nil
}

// Receipt identifies the revision written without returning vault content.
type Receipt struct {
	ID string `json:"id"`
	// Revision is the revision number Brain answered; a confirmation has none.
	Revision int64  `json:"revision,omitempty"`
	State    string `json:"state"`
	Replayed bool   `json:"replayed,omitempty"`
	ETag     string `json:"etag,omitempty"`
	// Head names the entry and its revision (Brain's newer token); send it
	// back unchanged, or its ETag form, in --if-match.
	Head           string `json:"head,omitempty"`
	LinksRewritten int    `json:"links_rewritten,omitempty"`
}

// ProposalReceipt identifies a proposal, not a live vault revision. A replay
// returns its current state, even when it has already been decided.
type ProposalReceipt struct {
	ID       string `json:"proposal_id"`
	State    string `json:"state"`
	Replayed bool   `json:"replayed,omitempty"`
}

func (*ProposalReceipt) Error() string {
	return "Brain returned a proposal rather than a live write"
}

func proposalReceipt(data []byte, reply http.Header) error {
	var proposal struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	if sonic.Unmarshal(data, &proposal) != nil || !ValidID(proposal.ID) || !validProposalState(proposal.State) {
		return ErrResponse
	}

	return &ProposalReceipt{proposal.ID, proposal.State, reply.Get("Idempotent-Replayed") == "true"}
}

// Put writes Markdown bytes under an idempotency key. With match (the entry
// tag its author read) it changes exactly that revision; without one it only
// creates (If-None-Match: *), never replacing whatever is there.
func (c *Client) Put(ctx context.Context, bearer, path string, body []byte, key, match string) (Receipt, error) {
	headers := http.Header{"Accept": {jsonType}, "Content-Type": {markdown}, "Idempotency-Key": {key}}
	if match != "" {
		headers.Set("If-Match", match)
	} else {
		headers.Set("If-None-Match", "*")
	}

	if !ValidPath(path) {
		return Receipt{}, errors.New("invalid Brain vault path")
	}

	data, reply, status, err := c.exchange(ctx, http.MethodPut, "/v1/vault"+path, bearer, body, headers,
		http.StatusOK, http.StatusCreated, http.StatusAccepted)
	if err != nil {
		return Receipt{}, err
	}

	if status == http.StatusAccepted {
		return Receipt{}, proposalReceipt(data, reply)
	}

	var answer struct {
		Receipt
		Warnings []struct {
			Code string `json:"code"`
		} `json:"warnings"`
	}
	if sonic.Unmarshal(data, &answer) != nil || answer.ID == "" || answer.Revision < 1 || answer.State == "" {
		return Receipt{}, ErrResponse
	}

	answer.Replayed = reply.Get("Idempotent-Replayed") == "true"

	// Brain answers an ETag (today) or a head in the body (newer); never parse either.
	if !answer.answerETag(reply.Get("ETag")) {
		return Receipt{}, ErrResponse
	}

	for _, warning := range answer.Warnings {
		if warning.Code == "link_rewritten" {
			answer.LinksRewritten++
		}
	}

	return answer.Receipt, nil
}

// ValidPath checks the transport-level path restrictions. Brain validates the
// scope, item kind and names; paths are not cleaned or silently redirected.
func ValidPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	if len(path) < 2 || len(path) > 512 || path[0] != '/' {
		return false
	}

	for _, c := range path {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', strings.ContainsRune("/._-", c):
		default:
			return false
		}
	}

	for segment := range strings.SplitSeq(path[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}

	return true
}

func (c *Client) vaultRequest(
	ctx context.Context,
	method, path, query, bearer string,
	body []byte,
	headers http.Header,
) ([]byte, http.Header, error) {
	if !ValidPath(path) {
		return nil, nil, errors.New("invalid Brain vault path")
	}

	return c.request(ctx, method, "/v1/vault"+path+query, bearer, body, headers)
}

func (c *Client) request(
	ctx context.Context,
	method, path, bearer string,
	body []byte,
	headers http.Header,
) ([]byte, http.Header, error) {
	data, reply, _, err := c.exchange(ctx, method, path, bearer, body, headers, http.StatusOK)

	return data, reply, err
}

func (c *Client) exchange(
	ctx context.Context,
	method, path, bearer string,
	body []byte,
	headers http.Header,
	statuses ...int,
) ([]byte, http.Header, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, 0, ErrTransport
	}

	req.Header = headers
	req.Header.Set("Authorization", "Bearer "+bearer)

	res, err := c.http.Do(req)
	if err != nil {
		return nil, nil, 0, ErrTransport
	}
	defer res.Body.Close() //nolint:errcheck // Read errors are checked before closing the response.

	media, _, mediaErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if !slices.Contains(statuses, res.StatusCode) {
		problem := &Problem{Status: res.StatusCode}
		if mediaErr == nil && media == "application/problem+json" {
			data, readErr := io.ReadAll(io.LimitReader(res.Body, 64<<10))
			if readErr == nil && sonic.Unmarshal(data, problem) != nil {
				problem.Code = ""
			}

			// Read apart, so an unexpected shape loses the entries, not the code.
			var named struct {
				Detail   string         `json:"detail"`
				Changes  []ProblemEntry `json:"changes"`
				Files    []TakenFile    `json:"files"`
				Problems []struct {
					Field   string `json:"field"`
					Message string `json:"message"`
				} `json:"problems"`
				Rejected *Rejection `json:"rejected"`
			}

			decoded := sonic.Unmarshal(data, &named) == nil
			problem.Detail = named.Detail

			// Any refusal may name the fields it is about.
			for _, refused := range named.Problems {
				if len(problem.Reasons) < maxProblemFields && problemField.MatchString(refused.Field) {
					problem.Reasons = append(problem.Reasons, ProblemReason{refused.Field, refused.Message})
				}

				if len(problem.Fields) < maxProblemFields && problemField.MatchString(refused.Field) &&
					!slices.Contains(problem.Fields, refused.Field) {
					problem.Fields = append(problem.Fields, refused.Field)
				}
			}

			switch problem.Code {
			case "withdrawn", "file_taken", "invalid_evidence", "evidence_required", "rejected",
				"revision_required", "stale_revision":
				if !decoded {
					break
				}

				if problem.Code == "withdrawn" && len(named.Changes) > 0 {
					problem.Withdrawn = &named.Changes[0]
				}

				problem.Entries = named.Changes[:min(len(named.Changes), maxProblemEntries)]
				problem.EntriesUnlisted = len(named.Changes) - len(problem.Entries)
				problem.Files = named.Files[:min(len(named.Files), maxTakenFiles)]
				problem.FilesUnlisted = len(named.Files) - len(problem.Files)
				problem.Rejected = named.Rejected
			}
		}

		return nil, nil, 0, problem
	}

	if res.StatusCode == http.StatusNoContent {
		return nil, res.Header, res.StatusCode, nil
	}

	if mediaErr != nil || media != headers.Get("Accept") {
		return nil, nil, 0, ErrResponse
	}

	limit := maxJSON
	if path == "/v1/render" {
		// Shared renders can contain the entire project selection, including images.
		limit = 16 << 20
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if err != nil || len(data) > limit {
		return nil, nil, 0, ErrResponse
	}

	return data, res.Header, res.StatusCode, nil
}
