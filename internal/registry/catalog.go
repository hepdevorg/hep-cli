package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Entry is one approved agent or skill at its latest approved commit.
type Entry struct {
	Kind string
	Name string
	// Source is the upstream repository's https URL.
	Source      string
	Commit      string
	Description string
}

// maxPage bounds one listing page, and maxPages the pages of one listing.
const (
	maxPage  = 8 << 20
	maxPages = 200
)

var (
	// safeName is a name hep passes to a tool: never an option.
	safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// ValidName reports whether name is an agent or skill name hep installs.
func ValidName(name string) bool { return safeName.MatchString(name) }

type entryJSON struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Source struct {
		URL string `json:"url"`
	} `json:"source"`
	Latest struct {
		Commit      string `json:"commit"`
		Description string `json:"description"`
	} `json:"latest"`
}

type pageJSON struct {
	Next   *string     `json:"next"`
	Agents []entryJSON `json:"agents"`
	Skills []entryJSON `json:"skills"`
}

// Client lists the Registry's catalog.
type Client struct {
	HTTP *http.Client
	// API is the Registry's API origin; Console names where keys are made.
	API, Console string
	UserAgent    string
	Key          []byte
}

// List is every approved entry of kind (KindAgent or KindSkill), following
// the listing's pages. Entries hep cannot install safely (a name that is
// not a plain name, a commit that is not a full commit ID) are left out.
func (c *Client) List(ctx context.Context, kind string) ([]Entry, error) {
	var (
		entries []Entry
		before  string
	)

	for range maxPages {
		page, err := c.page(ctx, kind, before)
		if err != nil {
			return nil, err
		}

		list := page.Agents
		if kind == KindSkill {
			list = page.Skills
		}

		for _, e := range list {
			if e.State != "approved" || !ValidName(e.Name) || !commitID.MatchString(e.Latest.Commit) {
				continue
			}

			entries = append(entries, Entry{
				Kind: kind, Name: e.Name, Source: e.Source.URL, Commit: e.Latest.Commit,
				Description: printable(e.Latest.Description),
			})
		}

		if page.Next == nil || *page.Next == "" || *page.Next == before {
			return entries, nil
		}

		before = *page.Next
	}

	return nil, errors.New("the hepos Registry's " + kind + " listing has too many pages")
}

func (c *Client) page(ctx context.Context, kind, before string) (*pageJSON, error) {
	query := url.Values{"state": {"approved"}}
	if before != "" {
		query.Set("before", before)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.API+"/v1/"+kind+"s?"+query.Encode(), http.NoBody)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+string(c.Key))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list the hepos Registry's %ss: %w", kind, err)
	}

	defer resp.Body.Close() //nolint:errcheck // a read-only body.

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, exit.New(exit.Auth, fmt.Sprintf("the hepos Registry refused the key (HTTP %d); create one in %s "+
			"and re-run with --key-stdin", resp.StatusCode, c.Console))
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("list the hepos Registry's %ss: HTTP %d", kind, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
	if err != nil {
		return nil, fmt.Errorf("list the hepos Registry's %ss: %w", kind, err)
	}

	if len(body) > maxPage {
		return nil, fmt.Errorf("list the hepos Registry's %ss: the answer is too large", kind)
	}

	var page pageJSON
	if err = sonic.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("list the hepos Registry's %ss: %w", kind, err)
	}

	return &page, nil
}

// printable is text from a source repository, safe to show in a terminal:
// one line without control or format characters (bidirectional overrides).
func printable(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar
	}), " ")
}
