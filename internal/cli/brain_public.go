package cli

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainPublicTimeout bounds finding the repository, and asking GitHub about it.
const brainPublicTimeout = 5 * time.Second

// gitHubAlias is how GitHub's own guide names SSH host aliases for a second
// account: github.com-<name>.
const gitHubAlias = "github.com-"

var (
	errBrainPublic = exit.New(exit.Blocked, "this repository is public on GitHub, and Brain would put your company's "+
		"instructions in files you commit; hep sets Brain up only in private repositories. Nothing was written")
	errBrainVisibility = exit.New(exit.Failure, "could not confirm that this repository is private, so nothing was "+
		"written. Check that github.com answers, and that `git remote get-url origin` shows an address whose host, or "+
		"SSH host alias, hep can look up here")
)

// requirePrivate refuses a checkout whose origin anyone can read on GitHub:
// Brain's instructions are the company's, in files meant to be committed. An
// origin elsewhere, or none, cannot be checked and is allowed.
func (c *brainCommands) requirePrivate(ctx context.Context, checkout *brainCheckoutFS) error {
	if c.private {
		return nil
	}

	repos, err := checkout.gitHubRepositories(ctx, c.env)

	for _, repo := range repos {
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

// userEnviron is the person's environment for programs that read their own
// configuration, without hep's secrets or Git's pointers to another repository.
func userEnviron(env *Env) []string {
	environ := []string{"GIT_OPTIONAL_LOCKS=0"}

	for name, value := range env.Source {
		switch name {
		case "GIT_CONFIG",
			"GIT_DIR",
			"GIT_WORK_TREE",
			"GIT_COMMON_DIR",
			"GIT_INDEX_FILE",
			"GIT_NAMESPACE",
			"GIT_OPTIONAL_LOCKS":
		default:
			if !strings.HasPrefix(name, "HEP_") {
				environ = append(environ, name+"="+value)
			}
		}
	}

	return environ
}

// gitHubRepositories are the repositories on GitHub that Git fetches origin
// from or pushes it to: none without an origin or for one elsewhere, and an
// error when hep cannot tell.
func (c *brainCheckoutFS) gitHubRepositories(ctx context.Context, env *Env) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, brainPublicTimeout)
	defer cancel()

	remotes, err := c.originURLs(ctx, env)
	if err != nil {
		return nil, err
	}

	var repos []string

	for _, remote := range remotes {
		repo, err := c.gitHubRepository(ctx, env, remote)
		if err != nil {
			return nil, err
		}

		if repo == "" {
			continue
		}

		repos = append(repos, repo)

		// A wiki is as public as its repository, but has no page of its own.
		if parent, ok := strings.CutSuffix(repo, ".wiki"); ok {
			repos = append(repos, parent)
		}
	}

	slices.Sort(repos)

	return slices.Compact(repos), nil
}

// originURLs are the addresses of origin after the person's configuration
// (insteadOf, includes) rewrote them, and those that name GitHub before it
// did, since a mirror does not make the repository private.
func (c *brainCheckoutFS) originURLs(ctx context.Context, env *Env) ([]string, error) {
	environ := userEnviron(env)

	raw, err := c.command(ctx, env, "git", environ,
		"config", "-z", "--get-regexp", `^remote\.origin\.(url|pushurl)$`)
	if err != nil {
		// Git exits 1 when nothing matches: there is no origin.
		if status, ok := errors.AsType[*exec.ExitError](err); ok && status.ExitCode() == 1 {
			return nil, nil
		}

		return nil, errBrainVisibility
	}

	var urls []string

	for entry := range strings.SplitSeq(string(raw), "\x00") {
		_, remote, _ := strings.Cut(entry, "\n")
		if _, host, _, _ := splitRemote(remote); isGitHub(host) {
			urls = append(urls, remote)
		}
	}

	for _, args := range [][]string{
		{"remote", "get-url", "--all", "origin"}, {"remote", "get-url", "--push", "--all", "origin"},
	} {
		out, err := c.command(ctx, env, "git", environ, args...)
		if err != nil {
			return nil, errBrainVisibility
		}

		urls = append(urls, strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' })...)
	}

	slices.Sort(urls)

	return slices.Compact(urls), nil
}

// gitHubRepository is the owner/name that remote has on GitHub, "" when it is
// somewhere else, and an error when hep cannot tell.
func (c *brainCheckoutFS) gitHubRepository(ctx context.Context, env *Env, remote string) (string, error) {
	// <helper>::<address> means what the helper makes of it; AWS's own is never GitHub.
	if helper, _, ok := strings.Cut(remote, "::"); ok && brainName(helper, "-+") {
		if helper == "codecommit" {
			return "", nil
		}

		return "", errBrainVisibility
	}

	user, host, path, kind := splitRemote(remote)
	if kind == localRemote {
		return "", nil
	}

	// A helper://address without a host is not one Git reaches over the web.
	if host == "" && kind == otherRemote {
		return "", nil
	}

	if !brainName(host, "_.-:") || strings.HasPrefix(host, "-") {
		return "", errBrainVisibility
	}

	if kind == sshRemote && !isGitHub(host) {
		var err error
		if host, err = c.sshHost(ctx, env, user, host); err != nil {
			return "", err
		}
	}

	// Anyone with its address can read a gist.
	if strings.EqualFold(host, "gist.github.com") {
		return "", errBrainVisibility
	}

	if !isGitHub(host) {
		return "", nil
	}

	repo := strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	// Accounts an enterprise manages have an underscore, as in jane_acme.
	if owner, name, _ := strings.Cut(repo, "/"); !validBrainRepo(strings.ReplaceAll(owner, "_", "-") + "/" + name) {
		return "", errBrainVisibility
	}

	return repo, nil
}

// sshHost is the host SSH connects to for host, which may be an alias in the
// person's SSH configuration. It makes no connection.
func (c *brainCheckoutFS) sshHost(ctx context.Context, env *Env, user, host string) (string, error) {
	target := host

	if user != "" {
		if !brainName(user, "_.-+@") || strings.HasPrefix(user, "-") {
			return "", errBrainVisibility
		}

		target = user + "@" + host
	}

	environ := userEnviron(env)
	name := host

	out, err := c.command(ctx, env, "ssh", environ, "-G", "--", target)
	if _, failed := errors.AsType[*exec.ExitError](err); failed || ctx.Err() != nil {
		return "", errBrainVisibility
	}

	for line := range strings.Lines(string(out)) {
		if value, ok := strings.CutPrefix(line, "hostname "); ok {
			name = strings.TrimSpace(value)
		}
	}

	if !strings.EqualFold(name, host) {
		return name, nil
	}

	// SSH repeats a name it has no alias for. That is a real host, unless it
	// looks like an alias for GitHub, or is one that only the SSH command Git
	// is told to use (or that is missing here) knows. hep never runs that
	// command: the checkout can set it.
	lower := strings.ToLower(host)
	dotless := !strings.ContainsAny(host, ".:") // An address is no alias.

	if strings.HasPrefix(lower, gitHubAlias) || dotless && strings.Contains(lower, "github") {
		return "", errBrainVisibility
	}

	if dotless && (err != nil || c.ownSSH(ctx, env, environ)) {
		return "", errBrainVisibility
	}

	return host, nil
}

// ownSSH is whether Git is told to use an SSH command of its own.
func (c *brainCheckoutFS) ownSSH(ctx context.Context, env *Env, environ []string) bool {
	if env.Source.Get("GIT_SSH_COMMAND") != "" || env.Source.Get("GIT_SSH") != "" {
		return true
	}

	out, err := c.command(ctx, env, "git", environ, "config", "--get", "core.sshCommand")
	status, exited := errors.AsType[*exec.ExitError](err)

	return len(out) > 0 || err != nil && (!exited || status.ExitCode() != 1)
}

func isGitHub(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")

	return host == "github.com" || host == "www.github.com" || host == "ssh.github.com"
}

// remoteKind is how Git reaches a remote.
type remoteKind int

const (
	localRemote remoteKind = iota // a path on this machine
	webRemote
	otherRemote // any other URL, for a remote helper or git://
	sshRemote
)

// splitRemote takes a Git remote apart. It reads what Git accepts, which is
// more than net/url does (a password with "%" or "^").
func splitRemote(remote string) (user, host, path string, kind remoteKind) {
	scheme, rest, isURL := strings.Cut(remote, "://")
	bracket := strings.Index(remote, "[")

	switch {
	case isURL && strings.EqualFold(scheme, "file"):
		return "", "", rest, localRemote
	case isURL:
		host, path, _ = strings.Cut(rest, "/")
		kind = otherRemote

		switch scheme = strings.ToLower(scheme); {
		case strings.Contains(scheme, "ssh"):
			kind = sshRemote
		case strings.HasPrefix(scheme, "http"):
			kind = webRemote
		}
	case bracket == 0:
		// [user@host:port]:path
		host, path, _ = strings.Cut(remote[1:], "]")
		path, kind = strings.TrimPrefix(path, ":"), sshRemote
	case bracket > 0 && remote[bracket-1] == '@':
		// user@[host:port]:path
		host, path, _ = strings.Cut(remote[bracket+1:], "]")
		host = remote[:bracket] + host
		path, kind = strings.TrimPrefix(path, ":"), sshRemote
	default:
		// [user@]host:path, unless a slash before the colon makes it a path.
		var found bool
		if host, path, found = strings.Cut(remote, ":"); !found || strings.Contains(host, "/") {
			return "", "", remote, localRemote
		}

		kind = sshRemote
	}

	if at := strings.LastIndex(host, "@"); at >= 0 {
		user, host = host[:at], host[at+1:]
		user, _, _ = strings.Cut(user, ":")
	}

	if address, ok := strings.CutPrefix(host, "["); ok {
		host, _, _ = strings.Cut(address, "]")
	} else if name, _, ok := strings.Cut(host, ":"); ok && strings.Count(host, ":") == 1 {
		host = name
	}

	path, _, _ = strings.Cut(path, "?")
	path, _, _ = strings.Cut(path, "#")

	return user, host, path, kind
}
