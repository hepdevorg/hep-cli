package registry

import (
	"strconv"
	"strings"
)

// Identity is who the Registry says made a version, and what it noticed about
// the source and its files. It is evidence to show, never a verdict.
type Identity struct {
	// Author is nil on a host whose accounts the Registry does not know.
	Author *Author `json:"author"`
	// Flag is the strongest of Checks: red, yellow or none; empty when the
	// Registry could not make every check yet.
	Flag   string          `json:"flag"`
	Checks []IdentityCheck `json:"checks"`
}

// Author is the account that owns the source.
type Author struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
	// Status is verified once a global administrator of hepos said whose
	// account it is.
	Status string `json:"status"`
}

// Publisher is the verified author an owner's name looks like.
type Publisher struct {
	Name   string `json:"name"`
	Domain string `json:"domain"`
	Owner  string `json:"owner"`
}

// IdentityCheck is one thing the Registry noticed: a code, how much it counts
// and, by code, what it is about.
type IdentityCheck struct {
	Code      string     `json:"code"`
	Flag      string     `json:"flag"`
	Publisher *Publisher `json:"publisher,omitempty"`
	AgeDays   *int       `json:"age_days,omitempty"`
	SourceURL string     `json:"source_url,omitempty"`
	Host      string     `json:"host,omitempty"`
	Hosts     []string   `json:"hosts,omitempty"`
}

// Flags of an IdentityCheck. Any other is a notice.
const (
	flagRed    = "red"
	flagYellow = "yellow"
)

// maxShownHosts bounds the hosts a notice names.
const maxShownHosts = 3

// PublishedBy says who made the artifact of repo (host/owner/repo). The check
// mark says whose account it is, not what the artifact does.
func (i *Identity) PublishedBy(repo string) string {
	switch {
	case i.Author == nil:
		return "From " + repo
	case i.Author.Status == "verified":
		return "✓ Verified author: " + label(i.Author.Name, i.Author.Domain) + ", from " + repo
	default:
		return "Author not verified, from " + repo
	}
}

// Notices are the checks in words, one line each, with how much it counts. A
// code this hep does not know is named, not dropped.
func (i *Identity) Notices(repo, kind, name string) []string {
	notices := make([]string, 0, len(i.Checks)+1)

	for _, c := range i.Checks {
		level := "Note: "

		switch c.Flag {
		case flagRed:
			level = "RED FLAG: "
		case flagYellow:
			level = "Yellow flag: "
		}

		notices = append(notices, level+c.sentence(repo, kind, name))
	}

	if i.Flag == "" {
		notices = append(notices, "Note: hepos Registry has not finished checking it.")
	}

	return notices
}

func (c IdentityCheck) sentence(repo, kind, name string) string {
	_, path, _ := strings.Cut(repo, "/")
	owner, _, _ := strings.Cut(path, "/")

	switch {
	case c.Code == "lookalike_publisher" && c.Publisher != nil:
		return "the owner is " + owner + ", but " + label(c.Publisher.Name, c.Publisher.Domain) + " publishes as " +
			reasonText(c.Publisher.Owner) + "."
	case c.Code == "rejected_author":
		return "according to hepos's administrators, the owner's account isn't who it says."
	case c.Code == "unmerged_source":
		return "it comes from a pull request, not from a branch of the repository: its owner may never have accepted it."
	case c.Code == "repository_replaced":
		return "this address now leads to a different repository than the one your workspace approved before."
	case c.Code == "disposable_source" && c.Host != "":
		return "it is published on " + reasonText(c.Host) + ", where anyone gets an address within minutes."
	case c.Code == "disposable_link" && len(c.Hosts) > 0:
		return "its files link to " + c.hosts() + ", where anyone gets an address within minutes."
	case c.Code == "site_link" && len(c.Hosts) > 0:
		return "its files link to " + c.hosts() + ", where anyone can publish a site."
	case c.Code == "new_repository" && c.AgeDays != nil:
		return "the repository was created " + daysAgo(*c.AgeDays) + "."
	case c.Code == "new_committers" && c.AgeDays != nil:
		return "every account known to have changed it is new; the oldest was created " + daysAgo(*c.AgeDays) + "."
	case c.Code == "new_owner" && c.AgeDays != nil:
		return "the owner's account was created " + daysAgo(*c.AgeDays) + "."
	case c.Code == "unusual_source" && c.Host != "":
		return "it comes from " + reasonText(c.Host) + ", not from a code host like GitHub or GitLab."
	case c.Code == "name_in_use":
		return "your workspace already uses the " + kind + " " + name + " from " +
			strings.TrimSuffix(strings.TrimPrefix(reasonText(c.SourceURL), "https://"), ".git") + "."
	default:
		return "hepos Registry noticed " + reasonText(c.Code) + "."
	}
}

func (c IdentityCheck) hosts() string {
	shown := make([]string, 0, maxShownHosts+1)
	for _, host := range c.Hosts[:min(len(c.Hosts), maxShownHosts)] {
		shown = append(shown, reasonText(host))
	}

	if len(c.Hosts) > maxShownHosts {
		shown = append(shown, "others")
	}

	if len(shown) == 1 {
		return shown[0]
	}

	return strings.Join(shown[:len(shown)-1], ", ") + " and " + shown[len(shown)-1]
}

func label(name, domain string) string {
	if domain == "" {
		return reasonText(name)
	}

	return reasonText(name) + " (" + reasonText(domain) + ")"
}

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
