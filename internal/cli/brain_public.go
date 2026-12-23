package cli

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainPublicTimeout bounds asking GitHub about one repository.
const brainPublicTimeout = 5 * time.Second

var (
	errBrainPublic = exit.New(exit.Blocked, "this repository is public on GitHub, and Brain would put your company's "+
		"instructions in files you commit; hep sets Brain up only in private repositories. Nothing was written")
	errBrainVisibility = exit.New(exit.Failure, "could not confirm with GitHub that this repository is private; "+
		"nothing was written. Try again when github.com answers")
)

// requirePrivate refuses a checkout whose origin anyone can read on GitHub:
// Brain's instructions are the company's, in files meant to be committed. An
// origin elsewhere, or none, cannot be checked and is allowed.
func (c *brainCommands) requirePrivate(ctx context.Context, checkout *brainCheckoutFS) error {
	if c.private {
		return nil
	}

	out, err := checkout.git(ctx, c.env,
		"config", "--local", "--no-includes", "-z", "--get-regexp", `^remote\.origin\.(url|pushurl)$`)
	if err != nil {
		// Git exits 1 when no key matches.
		if status, ok := errors.AsType[*exec.ExitError](err); !ok || status.ExitCode() != 1 {
			return errBrainRead
		}
	}

	asked := ""

	for entry := range strings.SplitSeq(string(out), "\x00") {
		_, remote, _ := strings.Cut(entry, "\n")

		repo := gitHubRepository(remote)
		if repo == "" || repo == asked {
			continue
		}

		if err := c.refusePublic(ctx, repo); err != nil {
			return err
		}

		asked = repo
	}

	c.private = true

	return nil
}

// refusePublic asks GitHub, signed out, for repo's page. It answers 200 for a
// public repository, a redirect for a renamed public one, and 404 for one
// that is private or does not exist. Any other answer proves nothing.
func (c *brainCommands) refusePublic(ctx context.Context, repo string) error {
	asking, cancel := context.WithTimeout(ctx, brainPublicTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(asking, http.MethodHead, "https://github.com/"+repo, http.NoBody)
	if err != nil {
		return errBrainVisibility
	}

	client := &http.Client{}
	if hooks := c.env.Gateway; hooks != nil && hooks.HTTP != nil {
		*client = *hooks.HTTP
	}

	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return errBrainVisibility
	}

	resp.Body.Close() //nolint:errcheck,gosec // A HEAD answer has no body.

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil
	case resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusBadRequest:
		return errBrainPublic
	default:
		return errBrainVisibility
	}
}

// gitHubRepository is the owner/name a Git remote has on github.com, "" for
// any other remote. "github.com-<name>" is how GitHub's own guide names SSH
// host aliases for a second account.
func gitHubRepository(remote string) string {
	if !strings.Contains(remote, "://") {
		// Git's scp-style [user@]host:path form.
		host, path, ok := strings.Cut(remote, ":")
		if !ok {
			return ""
		}

		remote = "ssh://" + host + "/" + path
	}

	u, err := url.Parse(remote)
	if err != nil {
		return ""
	}

	switch host := strings.ToLower(u.Hostname()); {
	case host == "github.com", host == "www.github.com", host == "ssh.github.com",
		strings.HasPrefix(host, "github.com-"):
	default:
		return ""
	}

	repo := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if !validBrainRepo(repo) {
		return ""
	}

	return repo
}
