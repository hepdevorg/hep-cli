package cli_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"

	"github.com/hepdevorg/hep-cli/internal/approvals"
	"github.com/hepdevorg/hep-cli/internal/capture"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// fakeBrowser renders a distinct body per side, viewport and theme.
type fakeBrowser struct {
	shots atomic.Int64
	// fail makes every shot fail with this error.
	fail error
	// during runs before the first shot (a change made during a capture).
	during func()
	// first and second are the hosts of the first two shots (before, after).
	first, second atomic.Pointer[string]
}

func (b *fakeBrowser) Product() string { return "chrome/131.0.6778.85" }

func (b *fakeBrowser) Shoot(
	_ context.Context,
	target *url.URL,
	v capture.Viewport,
	theme string,
) (capture.Shot, error) {
	host := target.Host

	switch b.shots.Add(1) {
	case 1:
		b.first.Store(&host)

		if b.during != nil {
			b.during()
		}
	case 2:
		b.second.Store(&host)
	}

	if b.fail != nil {
		return capture.Shot{}, b.fail
	}

	return capture.Shot{
		PNG:   pngBytes(v.Width, v.Height, target.Host+" "+v.Name+" "+theme),
		Parts: []byte(`{"v":1,"parts":[]}`),
	}, nil
}

func (b *fakeBrowser) hosts() []string {
	var hosts []string

	for _, h := range []*string{b.first.Load(), b.second.Load()} {
		if h != nil {
			hosts = append(hosts, *h)
		}
	}

	return hosts
}

func (b *fakeBrowser) Close() error { return nil }

func (f *approvalsFixture) launchBrowser(context.Context) (capture.Browser, error) {
	if f.browser == nil {
		f.browser = &fakeBrowser{}
	}

	return f.browser, nil
}

// preview is a loopback preview server whose build proof names commit.
func (f *approvalsFixture) preview(commit *atomic.Pointer[string]) string {
	f.t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != capture.BuildProofPath {
			http.NotFound(w, r)

			return
		}

		if n := f.proofs.Add(1); f.onProof != nil {
			f.onProof(n)
		}

		value := commit.Load()
		if value == nil {
			http.NotFound(w, r)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, `{"commit":"`+*value+`"}`); err != nil {
			f.t.Error(err)
		}
	}))
	f.t.Cleanup(server.Close)

	return server.URL
}

// captureArgs are a capture's arguments with previews serving HEAD.
func (f *approvalsFixture) captureArgs(extra ...string) ([]string, *atomic.Pointer[string]) {
	f.t.Helper()
	f.answers["GET /v1/workspace"] = `{"workspace_id":"` + workspaceID + `","name":"Acme","role":""}`

	commit := &atomic.Pointer[string]{}
	commit.Store(&f.commit)

	before, after := f.preview(commit), f.preview(commit)

	return append([]string{
		"approvals",
		"capture",
		"--id",
		proposalID,
		"--title",
		"Checkout redesign",
		"--summary",
		"Larger button",
		"--harness",
		"omp",
		"--rationale",
		"People missed it",
		"--before",
		before + "/?story=checkout",
		"--after",
		after,
		"--out",
		filepath.Join(f.home, "capture"),
	}, extra...), commit
}

func TestApprovalsCaptureWritesABundleProposeSubmits(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, _ := f.captureArgs("--covered", "web", "--json")

	stdout, stderr, code := f.run(args...)
	if code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	var report struct {
		ProposalID string `json:"proposal_id"`
		Revision   string `json:"revision"`
		Commit     string `json:"commit"`
		Captures   int    `json:"captures"`
	}

	decodeInto(t, stdout, &report)

	bundle, err := approvals.OpenBundle(filepath.Join(f.home, "capture"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := bundle.Close(); err != nil {
			t.Error(err)
		}
	})

	m := bundle.Manifest
	if report.Revision != bundle.Revision || report.Commit != f.commit || report.Captures != 8 ||
		report.ProposalID != proposalID {
		t.Errorf("report %+v; want the bundle's revision %s at %s with 8 captures", report, bundle.Revision, f.commit)
	}

	if m.WorkspaceID != workspaceID || m.Source.Repository != "github.com/acme/site" || m.Source.Commit != f.commit ||
		len(m.Source.Covered) != 1 || m.Source.Covered[0] != (manifest.Covered{Path: "web", Tree: f.tree}) ||
		m.Summary != "Larger button" || m.Harness != "omp" || m.Rationale != "People missed it" || m.PolicyID != "" {
		t.Errorf("manifest %+v; want the workspace, HEAD and web's tree", m)
	}

	if m.CaptureEnv != (manifest.CaptureEnv{
		Tool: "hep/dev", Browser: "chrome/131.0.6778.85", DeviceScale: 1, ReducedMotion: true,
	}) {
		t.Errorf("capture_env %+v", m.CaptureEnv)
	}

	seen := map[string]bool{}

	for _, c := range m.Captures {
		seen[c.Side+" "+c.Viewport+" "+c.Theme] = true

		if file, _, err := bundle.Artifact(strings.TrimPrefix(c.Artifact, manifest.ArtifactPrefix)); err != nil {
			t.Errorf("capture %+v is not in the bundle: %v", c, err)
		} else if err = file.Close(); err != nil {
			t.Error(err)
		}
	}

	if len(seen) != 8 {
		t.Errorf("captures %v; want before/after × desktop/mobile × light/dark", seen)
	}

	if _, stderr, code = f.run("approvals", "propose", filepath.Join(f.home, "capture")); code != 0 {
		t.Errorf("propose the captured bundle: exit %d, %s", code, stderr)
	}
}

// Catches capture staying silent, or failing, when the summary offers a
// choice, and the warning reaching what --json prints.
func TestApprovalsCaptureWarnsAboutAChoiceInProse(t *testing.T) {
	t.Parallel()

	for summary, want := range map[string]bool{
		"I recommend A. For B or C, request changes and name it.": true,
		"The pay button is larger.":                               false,
	} {
		f := newApprovalsFixture(t)
		args, _ := f.captureArgs("--covered", "web", "--json", "--summary", summary)

		stdout, stderr, code := f.run(args...)
		if code != 0 || strings.Contains(stderr, "hep: warning: ") != want ||
			strings.Contains(stderr, "--option A") != want {
			t.Errorf("%q: exit %d, stderr %q; want a warning: %t", summary, code, stderr, want)
		}

		var report struct {
			Revision string `json:"revision"`
		}

		decodeInto(t, stdout, &report)

		if report.Revision == "" {
			t.Errorf("%q: no revision in %s", summary, stdout)
		}
	}
}

func TestApprovalsCaptureBindsDistinctBeforeBuild(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	base := f.commit
	f.change()
	f.commit = f.git("rev-parse", "HEAD")
	args, _ := f.captureArgs("--covered", "web")
	before := &atomic.Pointer[string]{}
	before.Store(&base)

	for i, arg := range args {
		if arg == "--before" {
			args[i+1] = f.preview(before)

			break
		}
	}

	t.Run("records both commits", func(t *testing.T) {
		out := filepath.Join(f.home, "two-commits")
		if _, stderr, code := f.run(append(append([]string(nil), args...), "--out", out)...); code != 0 {
			t.Fatalf("capture: exit %d, %s", code, stderr)
		}

		source := openCaptured(t, out).Manifest.Source
		if source.Base != base || source.Commit != f.commit {
			t.Errorf("source %+v; want before %s and after %s", source, base, f.commit)
		}
	})

	t.Run("rejects a before build that changes during capture", func(t *testing.T) {
		f.browser = &fakeBrowser{during: func() { before.Store(&f.commit) }}
		out := filepath.Join(f.home, "changed-before")
		_, stderr, code := f.run(append(append([]string(nil), args...), "--out", out)...)

		if code != int(exit.Blocked) || !strings.Contains(stderr, "--before") {
			t.Fatalf("capture: exit %d, %s; want refusal naming the before preview", code, stderr)
		}

		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused capture left a bundle: %v", err)
		}
	})

	t.Run("rejects a before build absent from the source repository", func(t *testing.T) {
		f.browser = &fakeBrowser{}
		unknown := strings.Repeat("a", 40)
		before.Store(&unknown)

		_, stderr, code := f.run(args...)
		if code != int(exit.Blocked) || !strings.Contains(stderr, "--before") ||
			!strings.Contains(stderr, "not in this repository") || f.browser.shots.Load() != 0 {
			t.Fatalf("capture: exit %d, %s; want an unknown before commit refused before rendering", code, stderr)
		}
	})
}

// TestApprovalsSHA256Repository: a repository with 64-hex object IDs can be
// captured, submitted and checked, its IDs whole. A preview answering an
// abbreviation, which git itself would resolve, proves nothing.
func TestApprovalsSHA256Repository(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixtureIn(t, "sha256")
	base := f.commit
	f.change()
	f.commit, f.tree = f.git("rev-parse", "HEAD"), f.git("rev-parse", "HEAD:web")

	if len(base) != 64 || len(f.commit) != 64 || len(f.tree) != 64 {
		t.Fatalf("the fixture's IDs %s, %s and %s are not SHA-256", base, f.commit, f.tree)
	}

	args, after := f.captureArgs("--covered", ".,README,web")
	before := &atomic.Pointer[string]{}
	before.Store(&base)

	args = append(args, "--before", f.preview(before))
	out := filepath.Join(f.home, "capture")

	refused := func(want string) {
		t.Helper()

		_, stderr, code := f.run(args...)
		if code != int(exit.Blocked) || !strings.Contains(stderr, want) {
			t.Errorf("capture: exit %d, %s; want a refusal naming %q", code, stderr, want)
		}

		if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a refused capture left a bundle: %v", err)
		}
	}

	shortBase, shortHead := base[:40], f.commit[:40]

	before.Store(&shortBase)
	refused("not in this repository")
	before.Store(&base)

	after.Store(&shortHead)
	refused("not HEAD")
	after.Store(&f.commit)

	f.browser = &fakeBrowser{during: func() { before.Store(&f.commit) }}

	refused("not the recorded before commit")
	before.Store(&base)

	f.browser = &fakeBrowser{}

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	source := openCaptured(t, out).Manifest.Source
	want := []manifest.Covered{
		{Path: ".", Tree: f.git("rev-parse", "HEAD^{tree}")},
		{Path: "README", Tree: f.git("rev-parse", "HEAD:README")},
		{Path: "web", Tree: f.tree},
	}

	if source.Base != base || source.Commit != f.commit || !slices.Equal(source.Covered, want) {
		t.Errorf("source %+v; want before %s, after %s and covered %+v", source, base, f.commit, want)
	}

	if _, stderr, code := f.run("approvals", "propose", out); code != 0 {
		t.Errorf("propose the captured bundle: exit %d, %s", code, stderr)
	}

	f.answers["GET /v1/proposals/"+proposalID+"/gate"] = `{"proposals":[` +
		f.gateEntry(proposalID, "approved", "intact") + `]}`

	if stdout, stderr, code := f.run("approvals", "check", proposalID); code != 0 {
		t.Errorf("check at the captured HEAD: exit %d\n%s\n%s", code, stdout, stderr)
	}

	f.write(filepath.Join(f.repo, "web", "page.txt"), "third\n")
	f.git("commit", "-q", "-am", "third")

	if stdout, stderr, code := f.run("approvals", "check", proposalID); code != int(exit.StaleCapture) ||
		!strings.Contains(stdout, approvals.ReasonChanged) {
		t.Errorf("check after web changed: exit %d; want %d\n%s\n%s", code, exit.StaleCapture, stdout, stderr)
	}
}

func TestApprovalsCaptureCoversTheRepositoryByDefault(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, _ := f.captureArgs()

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	bundle, err := approvals.OpenBundle(filepath.Join(f.home, "capture"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := bundle.Close(); err != nil {
			t.Error(err)
		}
	}()

	root := f.git("rev-parse", "HEAD^{tree}")
	if covered := bundle.Manifest.Source.Covered; len(covered) != 1 || covered[0].Path != "." ||
		covered[0].Tree != root {
		t.Errorf("covered %+v; want the root tree %s", covered, root)
	}
}

func TestApprovalsCaptureRefuses(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(f *approvalsFixture, commit *atomic.Pointer[string]) []string
		code  exit.Code
		want  string
		// shoots: the capture reaches the browser.
		shoots bool
	}{
		{
			name: "a modified covered file", code: exit.Blocked, want: "web/page.txt",
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.write(filepath.Join(f.repo, "web", "page.txt"), "edited\n")

				return nil
			},
		},
		{
			name: "an untracked covered file", code: exit.Blocked, want: "web/new.css",
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.write(filepath.Join(f.repo, "web", "new.css"), "body{}\n")

				return nil
			},
		},
		{
			name: "a staged covered file", code: exit.Blocked, want: "web/page.txt",
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.write(filepath.Join(f.repo, "web", "page.txt"), "staged\n")
				f.git("add", "web/page.txt")

				return nil
			},
		},
		{
			name: "a preview of another commit", code: exit.Blocked, want: "not HEAD",
			setup: func(_ *approvalsFixture, commit *atomic.Pointer[string]) []string {
				other := strings.Repeat("a", 40)
				commit.Store(&other)

				return nil
			},
		},
		{
			name: "a preview without a build proof", code: exit.Blocked, want: capture.BuildProofPath,
			setup: func(_ *approvalsFixture, commit *atomic.Pointer[string]) []string {
				commit.Store(nil)

				return nil
			},
		},
		{
			name: "a covered link", code: exit.Blocked, want: "not a directory or a regular file",
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				if err := os.Symlink("README", filepath.Join(f.repo, "readme-link")); err != nil {
					f.t.Fatal(err)
				}

				f.git("add", "readme-link")
				f.git("commit", "-q", "-m", "link")
				f.commit = f.git("rev-parse", "HEAD")

				return []string{"--covered", "readme-link"}
			},
		},
		{
			name: "a covered path HEAD lacks", code: exit.Blocked, want: "not a directory or a regular file",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--covered", "api"} },
		},
		{
			name: "a covered submodule changed under ignore=all", code: exit.Blocked, want: "sub",
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.submodule()

				return nil
			},
		},
		{
			name: "a covered path outside the repository", code: exit.Usage, want: "--covered",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--covered", "../x"} },
		},
		{
			name: "a blank change note", code: exit.Usage, want: "summary",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--summary", " \t"} },
		},
		{
			name: "a change note over 8000 UTF-8 bytes", code: exit.Usage, want: "summary",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string {
				return []string{"--summary", strings.Repeat("é", 4001)}
			},
		},
		{
			name: "an empty harness", code: exit.Usage, want: "harness",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--harness", ""} },
		},
		{
			name: "a noncanonical harness", code: exit.Usage, want: "harness",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--harness", "OMP"} },
		},
		{
			name: "a remote preview", code: exit.Usage, want: "loopback",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string {
				return []string{"--after", "https://preview.example.com/"}
			},
		},
		{
			name: "a page the rules refuse", code: exit.Blocked, want: "redirect", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.browser = &fakeBrowser{fail: fmt.Errorf("%w: the page made a redirect", capture.ErrRefused)}

				return nil
			},
		},
		{
			name: "a commit during the capture", code: exit.Conflict, want: "HEAD moved", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.browser = &fakeBrowser{during: f.change}

				return nil
			},
		},
		{
			name: "an edit during the capture", code: exit.Conflict, want: "web/page.txt", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.browser = &fakeBrowser{during: func() {
					f.write(filepath.Join(f.repo, "web", "page.txt"), "edited\n")
				}}

				return nil
			},
		},
		{
			name: "an edit while the last build proof is read", code: exit.Conflict, want: "web/page.txt", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.onProof = func(n int64) {
					if n == 4 {
						f.write(filepath.Join(f.repo, "web", "page.txt"), "edited\n")
					}
				}

				return nil
			},
		},
		{
			name: "a rebuilt preview during the capture", code: exit.Blocked, want: "not the recorded before commit",
			shoots: true,
			setup: func(f *approvalsFixture, commit *atomic.Pointer[string]) []string {
				f.browser = &fakeBrowser{during: func() {
					other := strings.Repeat("b", 40)
					commit.Store(&other)
				}}

				return nil
			},
		},
		{
			name: "a bundle directory that exists", code: exit.Usage, want: "already exists", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.write(filepath.Join(f.home, "capture", "old"), "x")

				return nil
			},
		},
		{
			name: "a bundle directory hep cannot create", code: exit.Failure, want: "not a directory", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.write(filepath.Join(f.home, "file"), "x")

				return []string{"--out", filepath.Join(f.home, "file", "capture")}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			args, commit := f.captureArgs()
			args = append(args, tc.setup(f, commit)...)

			stdout, stderr, code := f.run(args...)
			if code != int(tc.code) || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d; want %d naming %q\n%s\n%s", code, tc.code, tc.want, stdout, stderr)
			}

			if shot := f.browser != nil && f.browser.shots.Load() > 0; shot && !tc.shoots {
				t.Error("the capture reached the browser")
			}

			if _, err := os.Stat(filepath.Join(f.home, "capture", manifest.BundleManifest)); !errors.Is(err,
				os.ErrNotExist) {
				t.Errorf("a refused capture left a manifest: %v", err)
			}
		})
	}
}

func TestApprovalsCaptureMockups(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	mockup := filepath.Join(f.home, "mockup")
	f.write(filepath.Join(mockup, "index.html"), "<!doctype html><p>after</p>")
	f.write(filepath.Join(mockup, "assets", "app.css"), "p{color:red}")

	args, _ := f.captureArgs("--mockup-after", mockup)

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	bundle, err := approvals.OpenBundle(filepath.Join(f.home, "capture"))
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := bundle.Close(); err != nil {
			t.Error(err)
		}
	}()

	mockups := bundle.Manifest.Mockups
	if len(mockups) != 1 || mockups[0].Side != "after" || mockups[0].Entry != "index.html" ||
		len(mockups[0].Files) != 3 || mockups[0].Files[0].Path != "assets/app.css" ||
		mockups[0].Files[2].Path != capture.MockupHelperFile {
		t.Fatalf("mockups %+v; want the after mockup's two files and the helper", mockups)
	}

	// Without the helper before every other script, a person could not point
	// at the mockup, or their click would also press what they point at.
	entry, _, err := bundle.Artifact(strings.TrimPrefix(mockups[0].Files[1].Artifact, manifest.ArtifactPrefix))
	if err != nil {
		t.Fatal(err)
	}

	page, err := io.ReadAll(entry)
	if err = errors.Join(err, entry.Close()); err != nil ||
		string(page) != `<!doctype html><script src="hep-point.js"></script><p>after</p>` {
		t.Errorf("the captured page %q, %v", page, err)
	}

	for name, write := range map[string]func(dir string){
		"a link": func(dir string) {
			if err := os.Symlink("/etc/passwd", filepath.Join(dir, "leak.html")); err != nil {
				t.Fatal(err)
			}
		},
		"an executable type":      func(dir string) { f.write(filepath.Join(dir, "run.sh"), "#!/bin/sh\n") },
		"no index.html":           func(dir string) { f.write(filepath.Join(dir, "other.html"), "<p>") },
		"an uppercase extension":  func(dir string) { f.write(filepath.Join(dir, "logo.PNG"), "png") },
		"a second HTML file":      func(dir string) { f.write(filepath.Join(dir, "about.html"), "<p>") },
		"a hidden path":           func(dir string) { f.write(filepath.Join(dir, ".well-known", "a.json"), "{}") },
		"a path with a space":     func(dir string) { f.write(filepath.Join(dir, "my file.css"), "p{}") },
		"an HTML file over 2 MiB": func(dir string) { f.write(filepath.Join(dir, "index.html"), strings.Repeat("x", 3<<20)) },
		"a PNG that is not one":   func(dir string) { f.write(filepath.Join(dir, "logo.png"), "not a png") },
		"the same bytes as two media types": func(dir string) {
			f.write(filepath.Join(dir, "a.css"), "")
			f.write(filepath.Join(dir, "a.js"), "")
		},
	} {
		dir := filepath.Join(f.home, "bad", strings.ReplaceAll(name, " ", "-"))
		if name != "no index.html" {
			f.write(filepath.Join(dir, "index.html"), "<p>")
		}

		write(dir)

		args, _ := f.captureArgs("--mockup-before", dir, "--out", dir+"-out")
		if _, stderr, code := f.run(args...); code != int(exit.Usage) {
			t.Errorf("a mockup with %s: exit %d, %s", name, code, stderr)
		}
	}
}

// submodule adds the submodule sub (ignore = all in .gitmodules), commits
// it, then commits inside it: the gitlink at the working tree differs from
// HEAD's, which a plain git status hides.
func (f *approvalsFixture) submodule() {
	f.t.Helper()

	inner := filepath.Join(f.home, "inner")
	f.write(filepath.Join(inner, "a.txt"), "a\n")
	f.gitIn(inner, "init", "-q", "-b", "main")
	f.gitIn(inner, "add", ".")
	f.gitIn(inner, "commit", "-q", "-m", "a")

	// git submodule is a shell script: it needs the system's tools.
	f.gitIn(f.repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", inner, "sub")
	f.git("config", "-f", ".gitmodules", "submodule.sub.ignore", "all")
	f.git("add", ".gitmodules")
	f.git("commit", "-q", "-m", "sub")
	f.commit = f.git("rev-parse", "HEAD")

	f.write(filepath.Join(f.repo, "sub", "a.txt"), "b\n")
	f.gitIn(filepath.Join(f.repo, "sub"), "commit", "-q", "-am", "b")
}

func (f *approvalsFixture) gitIn(dir string, args ...string) {
	f.t.Helper()

	env := append(f.gitEnv(), "PATH="+config.FromEnviron().Get("PATH"))
	command := exec.CommandContext(context.Background(), "git", args...) //nolint:gosec // G204: the fixture's git.
	command.Dir, command.Env = dir, env

	if out, err := command.CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// openCaptured opens the bundle a capture wrote to dir.
func openCaptured(t *testing.T, dir string) *approvals.Bundle {
	t.Helper()

	bundle, err := approvals.OpenBundle(dir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := bundle.Close(); err != nil {
			t.Error(err)
		}
	})

	return bundle
}

// TestApprovalsCaptureCoversAFile: a rule can name one file; the capture
// records its blob, as the gate compares it.
func TestApprovalsCaptureCoversAFile(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, _ := f.captureArgs("--covered", "README")

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	blob := f.git("rev-parse", "HEAD:README")
	if covered := openCaptured(t, filepath.Join(f.home, "capture")).Manifest.Source.Covered; len(covered) != 1 ||
		covered[0] != (manifest.Covered{Path: "README", Tree: blob}) {
		t.Errorf("covered %+v; want README's blob %s", covered, blob)
	}
}

// TestApprovalsCaptureIntoTheRepository: a bundle written under a covered
// path is not a change to the code it captures.
func TestApprovalsCaptureIntoTheRepository(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, _ := f.captureArgs("--out", filepath.Join(f.repo, "bundle"))

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture into the repository: exit %d, %s", code, stderr)
	}

	openCaptured(t, filepath.Join(f.repo, "bundle"))
}

// TestApprovalsCaptureIntoTheRepositoryThroughALink: a bundle written
// through a symlinked alias of a covered directory is not a change to the
// code it captures either.
func TestApprovalsCaptureIntoTheRepositoryThroughALink(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	alias := filepath.Join(f.home, "alias")

	if err := os.Symlink(f.repo, alias); err != nil {
		t.Fatal(err)
	}

	args, _ := f.captureArgs("--out", filepath.Join(alias, "bundle"))

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture through a link into the repository: exit %d, %s", code, stderr)
	}

	openCaptured(t, filepath.Join(f.repo, "bundle"))
}

// TestApprovalsCaptureReportsTheBundleItWrote: an --out alias retargeted
// during the capture does not move the bundle hep reports.
func TestApprovalsCaptureReportsTheBundleItWrote(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	written, elsewhere, alias := filepath.Join(f.home, "written dir"), filepath.Join(f.home, "elsewhere"),
		filepath.Join(f.home, "alias")

	for _, dir := range []string{written, elsewhere} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Symlink(written, alias); err != nil {
		t.Fatal(err)
	}

	f.browser = &fakeBrowser{during: func() {
		if err := errors.Join(os.Remove(alias), os.Symlink(elsewhere, alias)); err != nil {
			t.Error(err)
		}
	}}
	args, _ := f.captureArgs("--out", filepath.Join(alias, "bundle"))

	stdout, stderr, code := f.run(args...)
	if code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	resolved, err := filepath.EvalSymlinks(written)
	if err != nil {
		t.Fatal(err)
	}

	bundle := filepath.Join(resolved, "bundle")
	if want := "Bundle: " + bundle + "\nNext: hep approvals propose '" + bundle + "' --env qa\n"; !strings.Contains(
		stdout,
		want,
	) {
		t.Errorf("stdout %q; want %q", stdout, want)
	}

	openCaptured(t, filepath.Join(written, "bundle"))
}

// TestApprovalsCaptureLeavesNothingWhenRefused: a refused capture removes
// its bundle directory, so the same --out works next time.
func TestApprovalsCaptureLeavesNothingWhenRefused(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.browser = &fakeBrowser{fail: fmt.Errorf("%w: the page made a redirect", capture.ErrRefused)}
	args, _ := f.captureArgs()

	if _, _, code := f.run(args...); code != int(exit.Blocked) {
		t.Fatalf("refused capture: exit %d", code)
	}

	if _, err := os.Stat(filepath.Join(f.home, "capture")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused capture left its bundle directory: %v", err)
	}

	entries, err := os.ReadDir(f.home)
	if err != nil {
		t.Fatal(err)
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".hep-capture-") {
			t.Errorf("a refused capture left its staging directory %s", entry.Name())
		}
	}

	f.browser = &fakeBrowser{}

	if _, stderr, code := f.run(args...); code != 0 {
		t.Errorf("capture again into the same --out: exit %d, %s", code, stderr)
	}
}

// TestApprovalsCaptureKeepsLocalhost: a localhost preview keeps its host
// (for HTTP and TLS); hep reads its build proof at 127.0.0.1, where Chrome
// reaches it too.
func TestApprovalsCaptureKeepsLocalhost(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	f.browser = &fakeBrowser{}
	args, _ := f.captureArgs()

	for i, arg := range args {
		if strings.HasPrefix(arg, "http://127.0.0.1:") && args[i-1] == "--after" {
			args[i] = strings.Replace(arg, "127.0.0.1", "localhost", 1)
		}
	}

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	if hosts := f.browser.hosts(); len(hosts) != 2 || !strings.HasPrefix(hosts[1], "localhost:") {
		t.Errorf("pages loaded from %v; want the after page at localhost", hosts)
	}
}
