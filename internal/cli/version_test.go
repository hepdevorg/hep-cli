package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/version"
)

// fakeReleases answers Latest with tag, or err, and counts the asks.
type fakeReleases struct {
	tag   atomic.Pointer[string]
	err   error
	asked atomic.Int64
}

func (f *fakeReleases) Latest(context.Context) (string, error) {
	f.asked.Add(1)

	if f.err != nil {
		return "", f.err
	}

	return *f.tag.Load(), nil
}

func newFakeReleases(tag string) *fakeReleases {
	f := &fakeReleases{}
	f.tag.Store(&tag)

	return f
}

type versionCheck struct {
	home       string
	releases   *fakeReleases
	now        time.Time
	build      string
	executable string
}

type checkedOutput struct {
	Version         string  `json:"version"`
	Platform        string  `json:"platform"`
	Latest          *string `json:"latest"`
	UpdateAvailable bool    `json:"update_available"`
	UpgradeCommand  string  `json:"upgrade_command"`
}

func (v *versionCheck) run(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	var out, errs bytes.Buffer

	env := &cli.Env{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errs,
		Source:      config.Source{"HOME": v.home},
		AccountHome: v.home,
		Keyring:     memRing{secrets: map[string]string{}},
		Terminal:    func(any) bool { return false },
		Executable:  func() (string, error) { return v.executable, nil },
		Version: &cli.VersionHooks{
			Releases: v.releases,
			Now:      func() time.Time { return v.now },
			Build: func() version.Info {
				return version.Info{Version: v.build, Go: "go1", Platform: "linux/amd64"}
			},
		},
	}
	code = cli.Execute(t.Context(), env, args)

	return out.String(), errs.String(), code
}

func (v *versionCheck) checkJSON(t *testing.T) checkedOutput {
	t.Helper()

	stdout, stderr, code := v.run(t, "version", "--json", "--check")

	var got checkedOutput
	if code != 0 || stderr != "" || sonic.UnmarshalString(stdout, &got) != nil {
		t.Fatalf("version --json --check = %q, %q, %d", stdout, stderr, code)
	}

	return got
}

func newVersionCheck(t *testing.T, tag string) *versionCheck {
	t.Helper()

	return &versionCheck{
		home: t.TempDir(), releases: newFakeReleases(tag), build: "v0.1.3",
		now:        time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
		executable: filepath.Join(t.TempDir(), ".local", "bin", "hep"),
	}
}

func TestVersionCheckReportsANewerRelease(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")

	got := v.checkJSON(t)
	if got.Version != "v0.1.3" || got.Platform == "" || got.Latest == nil || *got.Latest != "v0.1.4" ||
		!got.UpdateAvailable || got.UpgradeCommand != version.InstallUpgrade {
		t.Fatalf("version --json --check = %+v", got)
	}

	stdout, stderr, code := v.run(t, "version", "--check")
	want := "hep v0.1.3 (commit unknown, go1, linux/amd64)\nhep v0.1.4 is available; upgrade with: " +
		version.InstallUpgrade + "\n"

	if code != 0 || stderr != "" || stdout != want {
		t.Fatalf("version --check = %q, %q, %d; want %q", stdout, stderr, code, want)
	}
}

func TestVersionCheckOnTheLatestReleaseSaysNothingMore(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.3")

	if got := v.checkJSON(t); got.Latest == nil || *got.Latest != "v0.1.3" || got.UpdateAvailable {
		t.Fatalf("version --json --check = %+v", got)
	}

	stdout, _, code := v.run(t, "version", "--check")
	if code != 0 || stdout != "hep v0.1.3 (commit unknown, go1, linux/amd64)\n" {
		t.Fatalf("version --check = %q, %d", stdout, code)
	}

	stdout, _, _ = v.run(t, "version", "--json")
	if strings.Contains(stdout, "latest") || strings.Contains(stdout, "upgrade_command") {
		t.Fatalf("version --json without --check = %q", stdout)
	}
}

func TestVersionCheckReusesTheReleaseFoundWithinADay(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")
	v.checkJSON(t)

	v.releases.tag.Store(new("v0.2.0"))
	v.now = v.now.Add(23 * time.Hour)

	if got := v.checkJSON(t); v.releases.asked.Load() != 1 || got.Latest == nil || *got.Latest != "v0.1.4" {
		t.Fatalf("within a day: asked %d times, latest %v", v.releases.asked.Load(), got.Latest)
	}
}

func TestVersionCheckAsksAgainAfterADay(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")
	v.checkJSON(t)

	v.releases.tag.Store(new("v0.2.0"))
	v.now = v.now.Add(25 * time.Hour)

	if got := v.checkJSON(t); v.releases.asked.Load() != 2 || got.Latest == nil || *got.Latest != "v0.2.0" {
		t.Fatalf("after a day: asked %d times, latest %v", v.releases.asked.Load(), got.Latest)
	}
}

func TestVersionCheckOfflineReportsNoRelease(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")
	v.releases.err = errors.New("dial tcp: lookup github.com: no such host")

	got := v.checkJSON(t)
	if got.Latest != nil || got.UpdateAvailable || got.UpgradeCommand != version.InstallUpgrade {
		t.Fatalf("offline version --json --check = %+v", got)
	}

	stdout, stderr, code := v.run(t, "version", "--check")
	if code != 0 || stderr != "" || stdout != "hep v0.1.3 (commit unknown, go1, linux/amd64)\n" {
		t.Fatalf("offline version --check = %q, %q, %d", stdout, stderr, code)
	}
}

func TestVersionCheckDoesNotRetryAFailedLookupWithinAnHour(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")
	v.releases.err = errors.New("dial tcp: lookup github.com: no such host")
	v.checkJSON(t)

	v.releases.err = nil
	v.now = v.now.Add(59 * time.Minute)

	if got := v.checkJSON(t); v.releases.asked.Load() != 1 || got.Latest != nil {
		t.Fatalf("within the hour after a failure: asked %d times, latest %v", v.releases.asked.Load(), got.Latest)
	}
}

func TestVersionCheckRetriesAFailedLookupAfterAnHour(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")
	v.releases.err = errors.New("dial tcp: lookup github.com: no such host")
	v.checkJSON(t)

	v.releases.err = nil
	v.now = v.now.Add(61 * time.Minute)

	if got := v.checkJSON(t); v.releases.asked.Load() != 2 || got.Latest == nil || *got.Latest != "v0.1.4" {
		t.Fatalf("an hour after a failure: asked %d times, latest %v", v.releases.asked.Load(), got.Latest)
	}

	v.now = v.now.Add(2 * time.Hour)
	if got := v.checkJSON(t); v.releases.asked.Load() != 2 || got.Latest == nil || *got.Latest != "v0.1.4" {
		t.Fatalf("a found release after a failure: asked %d times, latest %v", v.releases.asked.Load(), got.Latest)
	}
}

func TestVersionCheckDoesNotPrintACachedLatestThatIsNoVersion(t *testing.T) {
	t.Parallel()

	v := newVersionCheck(t, "v0.1.4")
	path := filepath.Join(v.home, ".local", "state", "hep", "release-check.json")

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	cached := `{"checked_at":"` + v.now.Add(-time.Minute).Format(time.RFC3339) + `","latest":"v9\u001b[2J"}`
	if err := os.WriteFile(path, []byte(cached), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := v.checkJSON(t); v.releases.asked.Load() != 1 || got.Latest == nil || *got.Latest != "v0.1.4" {
		t.Fatalf("with a cached latest that is no version: asked %d times, latest %v", v.releases.asked.Load(),
			got.Latest)
	}
}

func TestVersionCheckUpgradesAHomebrewInstallWithBrew(t *testing.T) {
	t.Parallel()

	prefix := t.TempDir()
	binary := filepath.Join(prefix, "Cellar", "hep", "0.1.3", "bin", "hep")
	link := filepath.Join(prefix, "bin", "hep")

	for _, dir := range []string{filepath.Dir(binary), filepath.Dir(link)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(binary, nil, 0o755); err != nil { //nolint:gosec // A fixture executable.
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join("..", "Cellar", "hep", "0.1.3", "bin", "hep"), link); err != nil {
		t.Fatal(err)
	}

	v := newVersionCheck(t, "v0.1.4")
	v.executable = link

	if got := v.checkJSON(t); got.UpgradeCommand != version.BrewUpgrade {
		t.Fatalf("Homebrew install upgrade_command = %q; want %q", got.UpgradeCommand, version.BrewUpgrade)
	}
}
