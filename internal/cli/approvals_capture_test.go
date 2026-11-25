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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hepdevorg/hepos-approvals/client/manifest"

	"github.com/hepdevorg/hep-cli/internal/approvals"
	"github.com/hepdevorg/hep-cli/internal/capture"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// fakeBrowser renders a distinct body per side, viewport and theme.
type fakeBrowser struct {
	shots atomic.Int64
	// fail makes every shot fail with this error.
	fail error
	// during runs before the first shot (a change made during a capture).
	during func()
}

func (b *fakeBrowser) Product() string { return "chrome/131.0.6778.85" }

func (b *fakeBrowser) Shoot(_ context.Context, target *url.URL, v capture.Viewport, theme string) ([]byte, error) {
	if b.shots.Add(1) == 1 && b.during != nil {
		b.during()
	}

	if b.fail != nil {
		return nil, b.fail
	}

	return fmt.Appendf(nil, "\x89PNG %s %s %s %d", target.Host, v.Name, theme, v.Width), nil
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
		"approvals", "capture", "--id", proposalID, "--title", "Checkout redesign", "--summary", "Larger button",
		"--rationale", "People missed it", "--before", before + "/?story=checkout", "--after", after,
		"--out", filepath.Join(f.home, "capture"),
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
		m.Summary != "Larger button" || m.Rationale != "People missed it" || m.PolicyID != "" {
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

	f.blobs.Store(int64(len(fixtureArtifacts)))

	if _, stderr, code = f.run("approvals", "propose", filepath.Join(f.home, "capture")); code != 0 {
		t.Errorf("propose the captured bundle: exit %d, %s", code, stderr)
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
			name: "a covered path that is a file", code: exit.Blocked, want: "not a directory",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--covered", "README"} },
		},
		{
			name: "a covered path HEAD lacks", code: exit.Blocked, want: "not a directory",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--covered", "api"} },
		},
		{
			name: "a covered path outside the repository", code: exit.Usage, want: "--covered",
			setup: func(*approvalsFixture, *atomic.Pointer[string]) []string { return []string{"--covered", "../x"} },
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
			name: "a rebuilt preview during the capture", code: exit.Blocked, want: "not HEAD", shoots: true,
			setup: func(f *approvalsFixture, commit *atomic.Pointer[string]) []string {
				f.browser = &fakeBrowser{during: func() {
					other := strings.Repeat("b", 40)
					commit.Store(&other)
				}}

				return nil
			},
		},
		{
			name: "a bundle directory that is not empty", code: exit.Usage, want: "not empty", shoots: true,
			setup: func(f *approvalsFixture, _ *atomic.Pointer[string]) []string {
				f.write(filepath.Join(f.home, "capture", "old"), "x")

				return nil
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
		len(mockups[0].Files) != 2 || mockups[0].Files[0].Path != "assets/app.css" {
		t.Errorf("mockups %+v; want the after mockup's two files", mockups)
	}

	for name, write := range map[string]func(dir string){
		"a link": func(dir string) {
			if err := os.Symlink("/etc/passwd", filepath.Join(dir, "leak.html")); err != nil {
				t.Fatal(err)
			}
		},
		"an executable type": func(dir string) { f.write(filepath.Join(dir, "run.sh"), "#!/bin/sh\n") },
		"no index.html":      func(dir string) { f.write(filepath.Join(dir, "other.html"), "<p>") },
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
