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

// LatestURL and PluginsLatestURL answer with a redirect to the newest release's
// tag page, on the same host: hep's, and the hepos plugin's, whose tags start
// with pluginTag.
const (
	LatestURL        = "https://github.com/hepdevorg/hep-cli/releases/latest"
	PluginsLatestURL = "https://github.com/hepdevorg/hep-plugins/releases/latest"
	pluginTag        = "hep--"
)

// CheckTimeout bounds one release check, the request included.
const CheckTimeout = 3 * time.Second

// Upgrade commands, as README.md and docs/install.md give them.
const (
	BrewUpgrade    = "brew upgrade hepdevorg/hep/hep"
	InstallUpgrade = "curl -q --proto '=https' --proto-redir '=https' -fsSL " +
		"https://github.com/hepdevorg/hep-cli/releases/latest/download/install.sh -o install.sh && sh install.sh"
)

// Releases reports the version (vX.Y.Z) of the newest published release.
type Releases interface {
	Latest(ctx context.Context) (string, error)
}

// GitHub reads the newest release from the redirect GitHub answers for a
// public repository's releases/latest page, which needs no token and no API
// rate limit.
type GitHub struct {
	HTTP *http.Client
	// URL is the repository's releases/latest page.
	URL string
	// Prefix is what its tags have before the version.
	Prefix string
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

// NewPlugins is NewGitHub for the releases of the hepos plugin.
func NewPlugins() GitHub {
	source := NewGitHub()
	source.URL, source.Prefix = PluginsLatestURL, pluginTag

	return source
}

// Latest returns the version the releases/latest redirect names.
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

	tag, ok := strings.CutPrefix(location.Path, strings.TrimSuffix(req.URL.Path, "latest")+"tag/"+g.Prefix)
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
