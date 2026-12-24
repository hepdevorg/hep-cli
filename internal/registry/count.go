package registry

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
)

// The bounds of one Count: the most entries the Registry lists on a page, the
// pages, and the entries read one by one.
const (
	countPage    = 200
	countPages   = 5
	countDetails = 10
)

// CountRefused is a Registry answer other than 200 to Count.
type CountRefused struct{ Status int }

func (e *CountRefused) Error() string {
	return "the hepos Registry answered HTTP " + strconv.Itoa(e.Status) + " to a listing"
}

// Count is how many approved entries List has for kind, without hepos's own. Unlike List it stays cheap: more
// is whether there may be others past its bounds. The Registry has no total,
// so Count reads its listing, and asks about an entry by itself only when its
// latest version is not approved but an earlier one can be.
func (c *Client) Count(ctx context.Context, kind string) (count int, more bool, err error) {
	query := url.Values{"limit": {strconv.Itoa(countPage)}}
	details := 0
	// List has one entry for each.
	counted := map[string]bool{}

	for range countPages {
		var page struct {
			Next   *string      `json:"next"`
			Agents []countEntry `json:"agents"`
			Skills []countEntry `json:"skills"`
		}

		status, err := c.authenticated(ctx, func(credential []byte) (int, error) {
			return c.request(ctx, kind, "/v1/"+kind+"s?"+query.Encode(), credential, &page)
		})
		if status != 0 && status != http.StatusOK {
			return 0, false, &CountRefused{Status: status}
		}

		if err != nil {
			return 0, false, err
		}

		list := page.Agents
		if kind == KindSkill {
			list = page.Skills
		}

		if list == nil {
			return 0, false, errors.New("the hepos Registry's " + kind + " listing has no " + kind + "s")
		}

		for _, e := range list {
			if e.Latest.State != "approved" {
				if e.Versions == 1 {
					continue
				}

				if details == countDetails {
					more = true

					continue
				}

				details++
			}

			entry, ok, err := c.entry(ctx, kind, e.entryJSON)
			if err != nil {
				return 0, false, err
			}

			if ok && entry.Refusal == nil && (kind != KindSkill || !OwnSkills(entry.Repo)) {
				counted[repoKey(entry.Repo)+":"+entry.Name] = true
			}
		}

		if page.Next == nil || *page.Next == "" || *page.Next == query.Get("before") {
			return len(counted), more, nil
		}

		query.Set("before", *page.Next)
	}

	return len(counted), true, nil
}

type countEntry struct {
	entryJSON
	Versions int `json:"versions"`
}
