package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// OwnSkills reports whether repo (host/owner/repo) has hepos's own skills, which
// come with the hepos plugin: hep neither lists nor installs them.
func OwnSkills(repo string) bool {
	return strings.EqualFold(repo, "github.com/hepdevorg/skills") ||
		strings.EqualFold(repo, "github.com/hepdevorg/hep-plugins")
}

// Entry is one agent or skill at its newest approved commit.
type Entry struct {
	// Refusal is why the Registry serves no version of it, which leaves Commit
	// empty; nil when one is approved.
	Refusal *Refusal
	// Identity is who published the version; nil when the Registry does not
	// say.
	Identity *Identity
	// Advice is what a skill does; nil when the Registry does not say.
	Advice *Advice
	Kind   string
	Name   string
	// Source is the upstream repository's https URL, and Repo its host and
	// path (github.com/acme/agents), which tells entries of the same name
	// apart.
	Source      string
	Repo        string
	Commit      string
	Description string
}

// SameRepo reports whether a and b (host/owner/repo) are one repository: GitHub
// takes an owner and a repository in any case.
func SameRepo(a, b string) bool { return repoKey(a) == repoKey(b) }

func repoKey(repo string) string {
	if lower := strings.ToLower(repo); strings.HasPrefix(lower, "github.com/") {
		return lower
	}

	return repo
}

// Same reports whether e and other are one agent or skill, whatever their
// versions and the spelling of their repository.
func (e Entry) Same(other Entry) bool {
	return e.Kind == other.Kind && e.Name == other.Name && SameRepo(e.Repo, other.Repo)
}

// Label is the entry's source-qualified name, host/owner/repo:name.
func (e Entry) Label() string { return e.Repo + ":" + e.Name }

// Matches reports whether want names the entry: its name, or its name
// qualified by its repository's exact path, host/owner/repo:name (or
// owner/repo:name, without the host).
func (e Entry) Matches(want string) bool {
	repo, name, qualified := strings.Cut(want, ":")
	if !qualified {
		return want == e.Name
	}

	host, _, _ := strings.Cut(e.Repo, "/")

	return name == e.Name && (SameRepo(repo, e.Repo) || SameRepo(host+"/"+repo, e.Repo))
}

// maxPage bounds one listing page, and maxPages the pages of one listing.
const (
	maxPage  = 8 << 20
	maxPages = 200
)

var (
	// safeName is a name hep passes to a tool: never an option.
	safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	// qualifiedName is a name qualified by its repository path.
	qualifiedName = regexp.MustCompile(`^([A-Za-z0-9_][A-Za-z0-9_.-]{0,99}/){1,8}[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}:` +
		`[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	entryID  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// ValidName reports whether name is an agent or skill name hep installs.
func ValidName(name string) bool { return safeName.MatchString(name) }

// ValidSelector reports whether want is a name or a repository-qualified
// name (owner/repo:name).
func ValidSelector(want string) bool {
	return safeName.MatchString(want) || qualifiedName.MatchString(want) && !strings.Contains(want, "..")
}

type versionJSON struct {
	Description string `json:"description"`
	resolveVersion
}

// approved reports whether the Registry serves v to the workspace.
func (v *versionJSON) approved() bool { return v.State == "approved" }

// unserved is why the Registry does not serve v, one that is not approved.
func (v *versionJSON) unserved(kind, name string) *Refusal {
	refusal := v.refusal()
	if refusal == nil {
		// A Registry that does not say why.
		state := v.State
		if !unapproved(state) {
			state = statePending
		}

		refusal = newRefusal(state, nil, "")
	}

	refusal.Kind, refusal.Name = kind, name

	return refusal
}

type entryJSON struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source struct {
		URL string `json:"url"`
	} `json:"source"`
	Latest versionJSON `json:"latest"`
}

type pageJSON struct {
	Next   *string     `json:"next"`
	Agents []entryJSON `json:"agents"`
	Skills []entryJSON `json:"skills"`
}

// Credential is the bearer the Registry's requests carry: hep's key, or an
// access token minted from hep's sign-in. rejected is one the Registry just
// refused (nil: none), which a token source never hands out again; a key
// comes back the same.
type Credential func(ctx context.Context, rejected []byte) ([]byte, error)

// Client reads the Registry's catalogue and submits publication snapshots.
type Client struct {
	HTTP       *http.Client
	Credential Credential
	// API is the Registry's API origin. Holder names the credential and
	// Remedy what to do when the Registry refuses it.
	API, Holder, Remedy string
	UserAgent           string
}

// List is every entry of kind (KindAgent or KindSkill), following the listing's
// pages, at its newest approved version: the latest, or else the detail's
// current one; one without says why (Refusal). Entries hep cannot install
// safely (a name that is not a plain name, a commit that is not a full commit
// ID, a source hep cannot fetch through the Registry) are left out.
//
// The Registry has an entry for each spelling of a repository's address. Of those
// that are one agent or skill (Entry.Same) List has the one installed reports as
// nearest to what hep installed (the highest; 0 for no relation), else an approved
// one before one that is not, else the first, which the Registry added last.
func (c *Client) List(ctx context.Context, kind string, installed func(Entry) int) ([]Entry, error) {
	var (
		entries []Entry
		before  string
	)

	better := func(a, b Entry) bool {
		if near, other := installed(a), installed(b); near != other {
			return near > other
		}

		return a.Refusal == nil && b.Refusal != nil
	}

	for range maxPages {
		var page pageJSON

		query := url.Values{}
		if before != "" {
			query.Set("before", before)
		}

		if err := c.get(ctx, kind, "/v1/"+kind+"s?"+query.Encode(), &page); err != nil {
			return nil, err
		}

		list := page.Agents
		if kind == KindSkill {
			list = page.Skills
		}

		for _, e := range list {
			entry, ok, err := c.entry(ctx, kind, e)
			if err != nil {
				return nil, err
			}

			if !ok {
				continue
			}

			if i := slices.IndexFunc(entries, entry.Same); i < 0 {
				entries = append(entries, entry)
			} else if better(entry, entries[i]) {
				entries[i] = entry
			}
		}

		if page.Next == nil || *page.Next == "" || *page.Next == before {
			return entries, nil
		}

		before = *page.Next
	}

	return nil, errors.New("the hepos Registry's " + kind + " listing has too many pages")
}

// entry is e at its newest approved version, or refused, and whether hep could
// install it.
func (c *Client) entry(ctx context.Context, kind string, e entryJSON) (Entry, bool, error) {
	repo, ok := repoPath(e.Source.URL)
	if !ok || !ValidName(e.Name) {
		return Entry{}, false, nil
	}

	version := e.Latest
	if !version.approved() {
		refused := Entry{Kind: kind, Name: e.Name, Source: e.Source.URL, Repo: repo}
		refused.Refusal = version.unserved(kind, e.Name)

		if !entryID.MatchString(e.ID) {
			return refused, true, nil
		}

		var detail struct {
			Current *versionJSON `json:"current"`
		}

		if err := c.get(ctx, kind, "/v1/"+kind+"s/"+e.ID, &detail); err != nil {
			return Entry{}, false, err
		}

		if detail.Current == nil || !detail.Current.approved() {
			return refused, true, nil
		}

		version = *detail.Current
	}

	if !commitID.MatchString(version.Commit) {
		return Entry{}, false, nil
	}

	return Entry{
		Kind: kind, Name: e.Name, Source: e.Source.URL, Repo: repo, Commit: version.Commit,
		Description: Printable(version.Description), Identity: version.Identity, Advice: version.Advice,
	}, true, nil
}

// get reads path into into.
func (c *Client) get(ctx context.Context, kind, path string, into any) error {
	status, err := c.authenticated(ctx, func(credential []byte) (int, error) {
		return c.request(ctx, kind, path, credential, into)
	})
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return exit.New(exit.Auth, fmt.Sprintf("the hepos Registry refused %s (HTTP %d); %s", c.Holder, status,
			c.Remedy))
	}

	return err
}

// authenticated retries a refusal (401) once with a different credential.
// The closure sends the same request again, without changing its workspace.
func (c *Client) authenticated(ctx context.Context, attempt func([]byte) (int, error)) (int, error) {
	credential, err := c.Credential(ctx, nil)
	if err != nil {
		return 0, err
	}

	status, err := attempt(credential)
	if status == http.StatusUnauthorized {
		next, nextErr := c.Credential(ctx, credential)
		if nextErr != nil {
			return 0, nextErr
		}

		if !bytes.Equal(next, credential) {
			return attempt(next)
		}
	}

	return status, err
}

// request is one GET of path with credential as the bearer, and its HTTP
// status; a refusal (401, 403) is the caller's to report.
func (c *Client) request(ctx context.Context, kind, path string, credential []byte, into any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.API+path, http.NoBody)
	if err != nil {
		return 0, err
	}

	req.Header.Set("Authorization", "Bearer "+string(credential))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.UserAgent)

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, fmt.Errorf("list the hepos Registry's %ss: %w", kind, err)
	}

	defer resp.Body.Close() //nolint:errcheck // a read-only body.

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return resp.StatusCode, nil
	case resp.StatusCode != http.StatusOK:
		return resp.StatusCode, fmt.Errorf("list the hepos Registry's %ss: HTTP %d", kind, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPage+1))
	if err != nil {
		return resp.StatusCode, fmt.Errorf("list the hepos Registry's %ss: %w", kind, err)
	}

	if len(body) > maxPage {
		return resp.StatusCode, fmt.Errorf("list the hepos Registry's %ss: the answer is too large", kind)
	}

	if err = sonic.Unmarshal(body, into); err != nil {
		return resp.StatusCode, fmt.Errorf("list the hepos Registry's %ss: %w", kind, err)
	}

	return resp.StatusCode, nil
}

// Printable is text from a source repository or a tool's lock, safe to
// show in a terminal: one line without control or format characters
// (bidirectional overrides).
func Printable(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar
	}), " ")
}
