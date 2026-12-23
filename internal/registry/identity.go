package registry

import (
	"strconv"
	"strings"
)

// Identity is who the Registry says published a version, and what it noticed
// about the source. It is evidence to show, never a verdict.
type Identity struct {
	// Publisher is nil when the Registry does not know the owner.
	Publisher *Publisher      `json:"publisher"`
	Checks    []IdentityCheck `json:"checks"`
}

// Publisher is a company or project the Registry's reviewed list knows.
type Publisher struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
	// Owner is the account it publishes from, in a look-alike check.
	Owner string `json:"owner,omitempty"`
}

// IdentityCheck is one thing the Registry noticed: a code and, by code, the
// publisher a name looks like, the repository's age or the other source.
type IdentityCheck struct {
	Code      string     `json:"code"`
	Publisher *Publisher `json:"publisher,omitempty"`
	AgeDays   *int       `json:"age_days,omitempty"`
	SourceURL string     `json:"source_url,omitempty"`
}

// PublishedBy says who published repo's artifact: the publisher by name and
// domain, or the repository as it is.
func (i *Identity) PublishedBy(repo string) string {
	if i.Publisher == nil {
		return "From github.com/" + repo
	}

	return "Published by " + i.Publisher.label() + ", from github.com/" + repo
}

// Notices are the checks in words, one sentence each. A code this hep does
// not know is named, not dropped.
func (i *Identity) Notices(repo, kind, name string) []string {
	owner, _, _ := strings.Cut(repo, "/")
	notices := make([]string, 0, len(i.Checks))

	for _, c := range i.Checks {
		switch {
		case c.Code == "lookalike_publisher" && c.Publisher != nil:
			notices = append(notices, "The owner is "+owner+". "+c.Publisher.label()+" publishes as "+
				reasonText(c.Publisher.Owner)+".")
		case c.Code == "repository_replaced":
			notices = append(notices,
				"This address now leads to a different repository than the one your workspace approved before.")
		case c.Code == "new_repository" && c.AgeDays != nil:
			notices = append(notices, "The repository was created "+daysAgo(*c.AgeDays)+".")
		case c.Code == "name_in_use":
			notices = append(notices, "Your workspace already uses the "+kind+" "+name+" from "+
				strings.TrimSuffix(strings.TrimPrefix(reasonText(c.SourceURL), "https://"), ".git")+".")
		default:
			notices = append(notices, "hepos Registry noticed "+reasonText(c.Code)+".")
		}
	}

	return notices
}

func (p *Publisher) label() string { return reasonText(p.Name) + " (" + reasonText(p.Domain) + ")" }

func daysAgo(days int) string {
	switch {
	case days < 1:
		return "today"
	case days == 1:
		return "yesterday"
	default:
		return strconv.Itoa(days) + " days ago"
	}
}
