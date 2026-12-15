package publish

import (
	"context"
	"io"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Takedown is why and when a Workspace or Document was taken down.
type Takedown struct {
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// Actor is the caller as the API sees it: the acting Member (nil for an
// automation key) with their role, and an API key's ID and kind (personal or
// automation; nil for a person's token).
type Actor struct {
	UserID  *string `json:"user_id"`
	Role    string  `json:"role"`
	KeyID   *string `json:"key_id"`
	KeyKind *string `json:"key_kind"`
}

// Workspace is the caller's Workspace.
type Workspace struct {
	WorkspaceID string    `json:"workspace_id"`
	Actor       Actor     `json:"actor"`
	TakenDown   *Takedown `json:"taken_down"`
}

// Document is a Document's state. Publish and Restore answer only Slug and
// CurrentRevision.
type Document struct {
	Slug            string     `json:"slug"`
	CurrentRevision int        `json:"current_revision"`
	State           string     `json:"state"`
	UnpublishedAt   *time.Time `json:"unpublished_at"`
	CreatedAt       time.Time  `json:"created_at"`
	TakenDown       *Takedown  `json:"taken_down"`
	URL             string     `json:"url"`
	// Access is who may read the Document (AccessPublic, AccessWorkspace or
	// AccessRestricted).
	Access string `json:"access"`
}

// Revision is one immutable Revision of a Document. PublishedByKeyID and
// PublishedByKeyKind name the API key that published it (nil for a person);
// PublishedByAgentID is historic, set only on Revisions a retired hepf Agent
// published.
type Revision struct {
	Number             int       `json:"number"`
	Title              string    `json:"title"`
	Description        string    `json:"description"`
	Tags               []string  `json:"tags"`
	SourceKind         string    `json:"source_kind"`
	CreatedAt          time.Time `json:"created_at"`
	PublishedByUserID  string    `json:"published_by_user_id"`
	PublishedByKeyID   *string   `json:"published_by_key_id"`
	PublishedByKeyKind *string   `json:"published_by_key_kind"`
	PublishedByAgentID *string   `json:"published_by_agent_id"`
	RestoredFrom       *int      `json:"restored_from"`
	URL                string    `json:"url"`
}

// File is one file of a Revision's manifest.
type File struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"content_type"`
}

// RevisionManifest is a Revision with its files.
type RevisionManifest struct {
	Revision

	Manifest []File `json:"manifest"`
}

// Entry is a Document with its Current Revision.
type Entry struct {
	Document Document `json:"document"`
	Revision Revision `json:"revision"`
}

// Item is one Feed or search result.
type Item struct {
	Slug            string    `json:"slug"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
	Tags            []string  `json:"tags"`
	CurrentRevision int       `json:"current_revision"`
	PublishedAt     time.Time `json:"published_at"`
	URL             string    `json:"url"`
	// PreviewURL is nil while no preview is ready, and always for a
	// Document that is not public.
	PreviewURL *string `json:"preview_url"`
	Access     string  `json:"access"`
}

// Workspace is the caller's Workspace.
func (c *Client) Workspace(ctx context.Context) (Workspace, error) {
	var v Workspace

	return v, c.call(ctx, http.MethodGet, "/v1/workspace", nil, &v)
}

// Document is a Document and its Current Revision.
func (c *Client) Document(ctx context.Context, slug string) (Entry, error) {
	var v Entry

	return v, c.call(ctx, http.MethodGet, documentPath(slug), nil, &v)
}

// Revision is Revision n of a Document with its manifest.
func (c *Client) Revision(ctx context.Context, slug string, n int) (RevisionManifest, error) {
	var v RevisionManifest

	return v, c.call(ctx, http.MethodGet, revisionPath(slug, n), nil, &v)
}

// Bundle is the zip of Revision n; the caller closes it.
func (c *Client) Bundle(ctx context.Context, slug string, n int) (io.ReadCloser, error) {
	response, err := c.send(ctx, http.MethodGet, revisionPath(slug, n)+"/bundle", nil, "")
	if err != nil {
		return nil, err
	}

	return response.Body, nil
}

// File is one file of Revision n and its content type; the caller closes it.
func (c *Client) File(ctx context.Context, slug string, n int, path string) (io.ReadCloser, string, error) {
	segments := strings.Split(path, "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}

	response, err := c.send(ctx, http.MethodGet, revisionPath(slug, n)+"/files/"+strings.Join(segments, "/"), nil, "")
	if err != nil {
		return nil, "", err
	}

	return response.Body, response.Header.Get("Content-Type"), nil
}

// Restore publishes a copy of Revision revision as the next Revision;
// expected, when not nil, must be the Current Revision.
func (c *Client) Restore(ctx context.Context, slug string, revision int, expected *int) (Entry, error) {
	var v Entry

	return v, c.call(ctx, http.MethodPost, documentPath(slug)+"/restore", struct {
		Revision         int  `json:"revision"`
		ExpectedRevision *int `json:"expected_revision,omitempty"`
	}{revision, expected}, &v)
}

// Unpublish takes a Document off its public URLs.
func (c *Client) Unpublish(ctx context.Context, slug string) (Entry, error) {
	var v Entry

	return v, c.call(ctx, http.MethodPost, documentPath(slug)+"/unpublish", nil, &v)
}

// ListOptions narrows Documents. Zero values are the API defaults.
type ListOptions struct {
	State string // published (default), unpublished or taken_down
	Tag   string
	Limit int // page size, 1 to 100
}

// Documents iterates the Workspace's Documents, page by page.
func (c *Client) Documents(ctx context.Context, o ListOptions) iter.Seq2[Entry, error] {
	q := url.Values{}
	set(q, "state", o.State)
	set(q, "tag", o.Tag)
	limit(q, o.Limit)

	return pages[Entry](ctx, c, "/v1/documents", q)
}

// Revisions iterates a Document's Revisions, newest first; limit is the
// page size (0 for the default).
func (c *Client) Revisions(ctx context.Context, slug string, pageSize int) iter.Seq2[Revision, error] {
	q := url.Values{}
	limit(q, pageSize)

	return pages[Revision](ctx, c, documentPath(slug)+"/revisions", q)
}

// FeedOptions narrows the Feed and search.
type FeedOptions struct {
	Tags  []string // every tag must match
	Limit int      // page size, 1 to 100
}

// Feed iterates the Workspace's published Documents, newest first.
func (c *Client) Feed(ctx context.Context, o FeedOptions) iter.Seq2[Item, error] {
	return pages[Item](ctx, c, "/v1/feed", feedQuery(o))
}

// Search iterates the published Documents matching q.
func (c *Client) Search(ctx context.Context, q string, o FeedOptions) iter.Seq2[Item, error] {
	v := feedQuery(o)
	v.Set("q", q)

	return pages[Item](ctx, c, "/v1/search", v)
}

func feedQuery(o FeedOptions) url.Values {
	q := url.Values{"tag": o.Tags}
	limit(q, o.Limit)

	return q
}

// pages follows next_cursor from path until the last page.
func pages[T any](ctx context.Context, c *Client, path string, q url.Values) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		q := maps.Clone(q) // each range starts at the first page

		for {
			var page struct {
				Items      []T    `json:"items"`
				NextCursor string `json:"next_cursor"`
			}

			if err := c.call(ctx, http.MethodGet, path+"?"+q.Encode(), nil, &page); err != nil {
				var zero T
				yield(zero, err)

				return
			}

			for _, it := range page.Items {
				if !yield(it, nil) {
					return
				}
			}

			if page.NextCursor == "" {
				return
			}

			q.Set("cursor", page.NextCursor)
		}
	}
}

func set(q url.Values, key, value string) {
	if value != "" {
		q.Set(key, value)
	}
}

func limit(q url.Values, n int) {
	if n > 0 {
		q.Set("limit", strconv.Itoa(n))
	}
}

func revisionPath(slug string, n int) string {
	return documentPath(slug) + "/revisions/" + strconv.Itoa(n)
}
