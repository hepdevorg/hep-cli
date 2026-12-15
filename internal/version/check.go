package version

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// LatestURL answers with a redirect to the newest hep release's tag page,
// tagPath followed by the tag, on the same host.
const (
	LatestURL = "https://github.com/hepdevorg/hep-cli/releases/latest"
	tagPath   = "/hepdevorg/hep-cli/releases/tag/"
)

// CheckTimeout bounds one release check, the request included.
const CheckTimeout = 3 * time.Second

// Upgrade commands, as README.md and docs/install.md give them.
const (
	BrewUpgrade    = "brew upgrade hepdevorg/hep/hep"
	InstallUpgrade = "curl -q --proto '=https' --proto-redir '=https' -fsSL " +
		"https://github.com/hepdevorg/hep-cli/releases/latest/download/install.sh -o install.sh && sh install.sh"
)

// Releases reports the tag of the newest published hep release.
type Releases interface {
	Latest(ctx context.Context) (string, error)
}

// GitHub reads the newest release from the redirect GitHub answers for a
// public repository's releases/latest page, which needs no token and no API
// rate limit.
type GitHub struct {
	HTTP *http.Client
	URL  string
}

// NewGitHub is the GitHub release source of hep, bounded by CheckTimeout and
// never following the redirect it reads.
func NewGitHub() GitHub {
	return GitHub{
		HTTP: &http.Client{
			Timeout:       CheckTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		URL: LatestURL,
	}
}

// Latest returns the tag the releases/latest redirect names.
func (g GitHub) Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, g.URL, http.NoBody)
	if err != nil {
		return "", err
	}

	resp, err := g.HTTP.Do(req)
	if err != nil {
		return "", err
	}

	if err := resp.Body.Close(); err != nil {
		return "", err
	}

	if resp.StatusCode < http.StatusMultipleChoices || resp.StatusCode >= http.StatusBadRequest {
		return "", errors.New("the latest release did not redirect to a tag")
	}

	noTag := errors.New("the latest release redirect names no release tag")

	location, err := resp.Location()
	if err != nil {
		return "", noTag
	}

	tag, ok := strings.CutPrefix(location.Path, tagPath)
	if !ok || location.Host != req.URL.Host || location.RawQuery != "" || !semver.IsValid(tag) {
		return "", noTag
	}

	return tag, nil
}

// Newer reports whether latest is a later release than current. A build
// without a release version (a source build: "dev", or the pseudo-version
// or +dirty version Go stamps from the checkout) is never told to upgrade.
func Newer(current, latest string) bool {
	return semver.IsValid(current) && !module.IsPseudoVersion(current) && semver.Build(current) == "" &&
		semver.IsValid(latest) && semver.Compare(latest, current) > 0
}

// UpgradeCommand is the command that upgrades the hep at executable: brew's
// for a Homebrew install (a binary under a Cellar), else the installer's.
func UpgradeCommand(executable string) string {
	if executable != "" {
		if resolved, err := filepath.EvalSymlinks(executable); err == nil {
			executable = resolved
		}

		if slices.Contains(strings.Split(filepath.ToSlash(executable), "/"), "Cellar") {
			return BrewUpgrade
		}
	}

	return InstallUpgrade
}
