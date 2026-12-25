package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	"github.com/hepdevorg/hep-cli/internal/version"
)

// VersionHooks overrides the release check's dependencies in tests; nil in hep.
type VersionHooks struct {
	// Releases replaces GitHub as the source of the newest release.
	Releases version.Releases
	// Plugins replaces GitHub as the source of the hepos plugin's newest release.
	Plugins version.Releases
	// Now replaces the clock the check's cache is aged by.
	Now func() time.Time
	// Build replaces this binary's build identity.
	Build func() version.Info
}

// How long a lookup's answer is reused before GitHub is asked again: a found
// release for a day, a failed lookup for an hour, so an offline machine
// does not spend the lookup's time on every check.
const (
	releaseCheckTTL = 24 * time.Hour
	failedCheckTTL  = time.Hour
)

// checkedVersion is `hep version --check`: the build, the newest release
// (null when it could not be found) and how to upgrade to it.
type checkedVersion struct {
	version.Info

	Latest          *string `json:"latest"`
	UpdateAvailable bool    `json:"update_available"`
	UpgradeCommand  string  `json:"upgrade_command"`
}

// releaseCache is the last lookup's answer, in hep's state directory; Latest
// is "" for a failed lookup.
type releaseCache struct {
	CheckedAt time.Time `json:"checked_at"`
	Latest    string    `json:"latest"`
}

func versionCommand(env *Env) *cobra.Command {
	var check bool

	command := &cobra.Command{
		Use:   "version",
		Short: "Print the hep version, commit and platform",
		Long: "Print the hep version, commit and platform. --check also looks for a newer hep release " +
			"(at most once a day, for up to 3 seconds) and says how to upgrade.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if check {
				return printCheckedVersion(cmd, env)
			}

			return printVersion(cmd, env)
		},
	}

	command.Flags().BoolVar(&check, "check", false, "Also report the newest hep release and how to upgrade")

	return command
}

// buildInfo is this binary's build identity.
func buildInfo(env *Env) version.Info {
	if env.Version != nil && env.Version.Build != nil {
		return env.Version.Build()
	}

	return version.Current()
}

// printVersion serves `hep version` and `hep --version`.
func printVersion(cmd *cobra.Command, env *Env) error {
	info := buildInfo(env)
	if jsonOutput(cmd) {
		return printJSON(cmd, info)
	}

	return printVersionLine(cmd, info)
}

func printVersionLine(cmd *cobra.Command, info version.Info) error {
	commit := info.Commit
	if commit == "" {
		commit = "unknown"
	} else if info.Modified {
		commit += "-modified"
	}

	_, err := fmt.Fprintf(cmd.OutOrStdout(), "hep %s (commit %s, %s, %s)\n",
		info.Version, commit, info.Go, info.Platform)

	return err
}

// printCheckedVersion serves `hep version --check`. Not finding the newest
// release is not a failure: it reports none.
func printCheckedVersion(cmd *cobra.Command, env *Env) error {
	checked := checkedVersion{Info: buildInfo(env), UpgradeCommand: version.UpgradeCommand(executablePath(env))}

	latest := latestRelease(cmd.Context(), env)
	if latest != "" {
		checked.Latest = &latest
		checked.UpdateAvailable = version.Newer(checked.Version, latest)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, checked)
	}

	if err := printVersionLine(cmd, checked.Info); err != nil || !checked.UpdateAvailable {
		return err
	}

	_, err := fmt.Fprintf(cmd.OutOrStdout(), "hep %s is available; upgrade with: %s\n", latest, checked.UpgradeCommand)

	return err
}

func executablePath(env *Env) string {
	if env.Executable == nil {
		return ""
	}

	path, err := env.Executable()
	if err != nil {
		return ""
	}

	return path
}

// latestRelease is hep's newest release, from the cache while its answer is
// fresh, else from the release source; "" when it is not known.
func latestRelease(ctx context.Context, env *Env) string {
	now, releases := env.clock(), version.Releases(version.NewGitHub())
	if hooks := env.Version; hooks != nil && hooks.Releases != nil {
		releases = hooks.Releases
	}

	path := releaseCachePath(env, "release-check.json")
	if cached, ok := readReleaseCache(path); ok {
		ttl := releaseCheckTTL
		if cached.Latest == "" {
			ttl = failedCheckTTL
		}

		if age := now().Sub(cached.CheckedAt); age >= 0 && age < ttl {
			return cached.Latest
		}
	}

	tag := lookUpRelease(ctx, releases)

	// An interrupted lookup says nothing about the network.
	if ctx.Err() == nil {
		writeReleaseCache(path, releaseCache{CheckedAt: now().UTC(), Latest: tag})
	}

	return tag
}

// clock is the clock release checks go by.
func (env *Env) clock() func() time.Time {
	if hooks := env.Version; hooks != nil && hooks.Now != nil {
		return hooks.Now
	}

	return time.Now
}

// lookUpRelease asks releases for the newest one, for up to CheckTimeout; "" when
// it does not answer.
func lookUpRelease(ctx context.Context, releases version.Releases) string {
	lookup, cancel := context.WithTimeout(ctx, version.CheckTimeout)
	defer cancel()

	tag, err := releases.Latest(lookup)
	if err != nil {
		return ""
	}

	return tag
}

// pluginCache is the cache file of the hepos plugin's newest release.
const pluginCache = "plugin-release-check.json"

// latestPlugin asks for the hepos plugin's newest release, always: an install must
// end at it. checked is whether that worked; else newest is the one hep knew of
// ("" for none).
func latestPlugin(ctx context.Context, env *Env) (newest string, checked bool) {
	releases := version.Releases(version.NewPlugins())
	if hooks := env.Version; hooks != nil && hooks.Plugins != nil {
		releases = hooks.Plugins
	}

	if newest = lookUpRelease(ctx, releases); newest == "" {
		return knownPlugin(env), false
	}

	writeReleaseCache(releaseCachePath(env, pluginCache), releaseCache{CheckedAt: env.clock()().UTC(), Latest: newest})

	return newest, true
}

// knownPlugin is the hepos plugin's newest release as an earlier install found it,
// however long ago; "" when none did.
func knownPlugin(env *Env) string {
	cached, _ := readReleaseCache(releaseCachePath(env, pluginCache))

	return cached.Latest
}

// releaseCachePath is <state home>/hep/<name>; "" without a usable home.
func releaseCachePath(env *Env, name string) string {
	dir, err := env.Source.StateHome()
	if err != nil {
		return ""
	}

	return filepath.Join(dir, "hep", name)
}

func readReleaseCache(path string) (releaseCache, bool) {
	if path == "" {
		return releaseCache{}, false
	}

	body, err := os.ReadFile(path) //nolint:gosec // hep's own state file.
	if err != nil {
		return releaseCache{}, false
	}

	var cached releaseCache
	if sonic.Unmarshal(body, &cached) != nil || cached.CheckedAt.IsZero() ||
		cached.Latest != "" && !semver.IsValid(cached.Latest) {
		return releaseCache{}, false
	}

	return cached, true
}

// writeReleaseCache records a lookup's answer. A cache that cannot be written
// only means the next check asks GitHub again.
func writeReleaseCache(path string, cached releaseCache) {
	body, err := sonic.Marshal(cached)
	if err != nil || path == "" {
		return
	}

	if os.MkdirAll(filepath.Dir(path), 0o700) == nil {
		_ = writeFileAtomic(path, body) //nolint:errcheck // unwritten, the next check asks GitHub again.
	}
}

// versionString is this build's version, as recorded in install manifests.
func versionString() string { return version.Current().Version }
