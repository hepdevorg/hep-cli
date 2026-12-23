package cli

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainPublicTimeout bounds asking GitHub about one repository.
const brainPublicTimeout = 5 * time.Second

var (
	errBrainPublic = exit.New(exit.Blocked, "this repository is public on GitHub, and Brain would put your company's "+
		"instructions in files you commit; hep sets Brain up only in private repositories. Nothing was written")
	errBrainVisibility = exit.New(exit.Failure, "could not confirm that this repository is private, so nothing was "+
		"written. Check that `git remote get-url origin` names it and that github.com answers, then try again")
)

// requirePrivate refuses a checkout whose origin anyone can read on GitHub:
// Brain's instructions are the company's, in files meant to be committed. An
// origin elsewhere, or none, cannot be checked and is allowed.
func (c *brainCommands) requirePrivate(ctx context.Context, checkout *brainCheckoutFS) error {
	if c.private {
		return nil
	}

	remotes, err := checkout.originURLs(ctx, c.env)

	var repos []string

	for i := 0; err == nil && i < len(remotes); i++ {
		var repo string

		repo, err = checkout.gitHubRepository(ctx, c.env, remotes[i])
		if repo != "" {
			repos = append(repos, repo)
		}

		// A wiki is as public as its repository, but has no page of its own.
		if parent, ok := strings.CutSuffix(repo, ".wiki"); ok {
			repos = append(repos, parent)
		}
	}

	slices.Sort(repos)

	for _, repo := range slices.Compact(repos) {
		if err == nil {
			err = c.refusePublic(ctx, repo)
		}
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	c.private = err == nil

	return err
}

// refusePublic asks GitHub, signed out, for repo's page. It answers 200 for a
// public repository, a redirect for a renamed public one, and 404 for one
// that is private or does not exist. Any other answer proves nothing.
func (c *brainCommands) refusePublic(ctx context.Context, repo string) error {
	ctx, cancel := context.WithTimeout(ctx, brainPublicTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://github.com/"+repo, http.NoBody)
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

// userEnviron is what Git and SSH need to read the person's own configuration.
func userEnviron(env *Env) []string {
	environ := []string{"GIT_OPTIONAL_LOCKS=0"}

	for _, name := range []string{
		"HOME", "PATH", "USER", "LOGNAME", "XDG_CONFIG_HOME",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
	} {
		if value, ok := env.Source[name]; ok {
			environ = append(environ, name+"="+value)
		}
	}

	return environ
}

// originURLs are the addresses Git fetches origin from and pushes it to, after
// the person's configuration (insteadOf, includes) has rewritten them; none
// without an origin.
func (c *brainCheckoutFS) originURLs(ctx context.Context, env *Env) ([]string, error) {
	environ := userEnviron(env)

	names, err := c.command(ctx, env, "git", environ, "remote")
	if err != nil {
		return nil, errBrainVisibility
	}

	if !slices.Contains(strings.Fields(string(names)), "origin") {
		return nil, nil
	}

	var urls []string

	for _, args := range [][]string{
		{"remote", "get-url", "--all", "origin"}, {"remote", "get-url", "--push", "--all", "origin"},
	} {
		out, err := c.command(ctx, env, "git", environ, args...)
		if err != nil {
			return nil, errBrainVisibility
		}

		urls = append(urls, strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' })...)
	}

	return urls, nil
}

// gitHubRepository is the owner/name that remote has on GitHub, "" when it is
// somewhere else, and an error when hep cannot tell.
func (c *brainCheckoutFS) gitHubRepository(ctx context.Context, env *Env, remote string) (string, error) {
	// <helper>::<address> means what the helper makes of it.
	if helper, _, ok := strings.Cut(remote, "::"); ok && brainName(helper, "-+") {
		return "", errBrainVisibility
	}

	host, path, ssh := splitRemote(remote)
	if ssh && !isGitHub(host) {
		var err error
		if host, err = c.sshHost(ctx, env, host); err != nil {
			return "", err
		}
	}

	if !isGitHub(host) {
		return "", nil
	}

	repo := strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if !validBrainRepo(repo) {
		return "", errBrainVisibility
	}

	return repo, nil
}

// sshHost is the host SSH connects to for host, which may be an alias in the
// person's SSH configuration. It makes no connection.
func (c *brainCheckoutFS) sshHost(ctx context.Context, env *Env, host string) (string, error) {
	if !brainName(host, "_.-:") || strings.HasPrefix(host, "-") {
		return "", errBrainVisibility
	}

	out, err := c.command(ctx, env, "ssh", userEnviron(env), "-G", "--", host)
	if err == nil {
		for line := range strings.Lines(string(out)) {
			if name, ok := strings.CutPrefix(line, "hostname "); ok {
				return strings.TrimSpace(name), nil
			}
		}
	}

	// Without SSH's word, only a full name that is not GitHub's is no alias.
	if !strings.Contains(host, ".") || strings.Contains(strings.ToLower(host), "github") {
		return "", errBrainVisibility
	}

	return host, nil
}

func isGitHub(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")

	return host == "github.com" || host == "www.github.com" || host == "ssh.github.com"
}

// splitRemote is the host and path of a Git remote, and whether Git reaches it
// over SSH; host is "" for a path on this machine. It reads what Git accepts,
// which is more than net/url does (a password with "%" or "^").
func splitRemote(remote string) (host, path string, ssh bool) {
	scheme, rest, isURL := strings.Cut(remote, "://")
	bracket := strings.Index(remote, "[")

	switch {
	case isURL && strings.EqualFold(scheme, "file"):
		return "", rest, false
	case isURL:
		host, path, _ = strings.Cut(rest, "/")
		ssh = strings.Contains(strings.ToLower(scheme), "ssh")
	case bracket == 0, bracket > 0 && remote[bracket-1] == '@':
		// [user@host:port]:path
		host, path, _ = strings.Cut(remote[bracket+1:], "]")
		path, ssh = strings.TrimPrefix(path, ":"), true
	default:
		// [user@]host:path, unless a slash before the colon makes it a path.
		host, path, ssh = strings.Cut(remote, ":")
		if !ssh || strings.Contains(host, "/") {
			return "", remote, false
		}
	}

	host = strings.Trim(host[strings.LastIndex(host, "@")+1:], "[]")
	if name, _, ok := strings.Cut(host, ":"); ok && strings.Count(host, ":") == 1 {
		host = name
	}

	path, _, _ = strings.Cut(path, "?")
	path, _, _ = strings.Cut(path, "#")

	return host, path, ssh
}
