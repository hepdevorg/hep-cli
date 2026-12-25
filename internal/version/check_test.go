package version_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/version"
)

func releaseServer(t *testing.T, status int, location string) version.GitHub {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/hepdevorg/hep-cli/releases/latest" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		if location != "" {
			w.Header().Set("Location", location)
		}

		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)

	source := version.NewGitHub()
	source.URL = server.URL + "/hepdevorg/hep-cli/releases/latest"

	return source
}

func TestGitHubReadsTheLatestTagFromTheRedirect(t *testing.T) {
	t.Parallel()

	source := releaseServer(t, http.StatusFound, "/hepdevorg/hep-cli/releases/tag/v0.1.4")

	tag, err := source.Latest(t.Context())
	if err != nil || tag != "v0.1.4" {
		t.Fatalf("Latest = %q, %v; want v0.1.4", tag, err)
	}
}

func TestGitHubRefusesAnswersWithoutAReleaseTag(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]struct {
		status   int
		location string
	}{
		"no redirect":     {http.StatusOK, ""},
		"not found":       {http.StatusNotFound, ""},
		"releases page":   {http.StatusFound, "/hepdevorg/hep-cli/releases"},
		"not a version":   {http.StatusFound, "/hepdevorg/hep-cli/releases/tag/nightly"},
		"sign-in walled":  {http.StatusFound, "/login?return_to=%2Freleases%2Ftag%2Fv1.0.0"},
		"sign-in, slash":  {http.StatusFound, "/login?return_to=/hepdevorg/hep-cli/releases/tag/v9.0.0"},
		"query on tag":    {http.StatusFound, "/hepdevorg/hep-cli/releases/tag/v9.0.0?x=1"},
		"foreign host":    {http.StatusFound, "https://evil.example/hepdevorg/hep-cli/releases/tag/v9.0.0"},
		"other repo":      {http.StatusFound, "/someone/hep-cli/releases/tag/v9.0.0"},
		"empty location":  {http.StatusFound, ""},
		"bare tag suffix": {http.StatusFound, "/releases/tag/v1.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if tag, err := releaseServer(t, answer.status, answer.location).Latest(t.Context()); err == nil {
				t.Fatalf("Latest = %q; want an error", tag)
			}
		})
	}
}

func TestNewer(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		current, latest string
		want            bool
	}{
		{"v0.1.3", "v0.1.4", true},
		{"v0.1.4", "v0.1.4", false},
		{"v0.2.0", "v0.1.4", false},
		{"v0.1.4-qa.3", "v0.1.4", true},
		{"v0.1.10", "v0.1.9", false},
		{"dev", "v0.1.4", false},
		{"v0.1.5-0.20261214090000-344f8963eaf9", "v0.1.5", false},
		{"v0.1.4+dirty", "v0.1.5", false},
		{"v0.1.3", "", false},
	} {
		if got := version.Newer(c.current, c.latest); got != c.want {
			t.Errorf("Newer(%q, %q) = %v; want %v", c.current, c.latest, got, c.want)
		}
	}
}

func TestUpgradeCommand(t *testing.T) {
	t.Parallel()

	for path, want := range map[string]string{
		"/opt/homebrew/Cellar/hep/0.1.4/bin/hep":              version.BrewUpgrade,
		"/home/linuxbrew/.linuxbrew/Cellar/hep/0.1.4/bin/hep": version.BrewUpgrade,
		"/home/someone/.local/bin/hep":                        version.InstallUpgrade,
		"/home/someone/Cellars/hep":                           version.InstallUpgrade,
		"":                                                    version.InstallUpgrade,
	} {
		if got := version.UpgradeCommand(path); got != want {
			t.Errorf("UpgradeCommand(%q) = %q; want %q", path, got, want)
		}
	}
}

// Catches a release of the plugin read by hep's tags, or the other way around.
func TestGitHubReadsThePluginsRelease(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/hepdevorg/hep-plugins/releases/tag/hep--v0.12.1")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(server.Close)

	source := version.NewPlugins()
	source.URL = server.URL + "/hepdevorg/hep-plugins/releases/latest"

	if tag, err := source.Latest(t.Context()); err != nil || tag != "v0.12.1" {
		t.Errorf("Latest = %q, %v; want v0.12.1", tag, err)
	}

	source.Prefix = ""
	if tag, err := source.Latest(t.Context()); err == nil {
		t.Errorf("without the prefix: %q", tag)
	}
}
