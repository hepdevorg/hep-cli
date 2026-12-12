package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/hepdevorg/hepos-approvals/client/manifest"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/approvals"
	"github.com/hepdevorg/hep-cli/internal/capture"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/version"
)

// chromeVariable names the Chrome or Chromium executable capture runs.
const chromeVariable = "HEP_CHROME"

// The studio's text limits.
const (
	maxTitle = 240
	maxProse = 8000
)

type captureFlags struct {
	id, title, kind, before, after, summary, rationale, harness string
	mockupBefore, mockupAfter, out                              string
	covered                                                     []string
}

// captureReport is what capture prints.
type captureReport struct {
	ProposalID string `json:"proposal_id"`
	Revision   string `json:"revision"`
	Bundle     string `json:"bundle"`
	Commit     string `json:"commit"`
	Captures   int    `json:"captures"`
	Mockups    int    `json:"mockups"`
}

func approvalsCaptureCommand(env *Env, envName *string) *cobra.Command {
	var flags captureFlags

	command := &cobra.Command{
		Use:   "capture",
		Short: "Render a visual change's eight captures into a local bundle",
		Long: "Render the before and after previews (desktop 1440x1000 and mobile 390x844, light and dark) in " +
			"your installed Chrome or Chromium (" + chromeVariable + " names another; Chrome " +
			strconv.Itoa(capture.MinChromeMajor) + " or later) and write a bundle that `hep approvals propose` " +
			"submits. Both previews must be loopback URLs whose server answers GET " + capture.BuildProofPath +
			` with {"commit": "<40 hex>"}. The before preview names a commit in the local repository; ` +
			"the after preview must name HEAD. Pages may load nothing but loopback URLs, without redirects. The covered " +
			"paths (--covered, repository-relative directories or files; name each path of the repository's rule; " +
			"default the whole repository) must have no " +
			"uncommitted changes; the manifest records both commits and the covered trees at HEAD. Nothing is uploaded; " +
			"hep reads the workspace of your Approvals credential. Write the summary for the person deciding: " +
			"what changed on screen and what to check, in plain language. The console shows the revision, commit " +
			"and covered paths itself, so leave out revision IDs, commit SHAs, ADR numbers, file paths and test results.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return exit.New(exit.Usage, fmt.Sprintf("%s takes no arguments (got %d)", cmd.CommandPath(), len(args)))
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runCapture(env, cmd, *envName, flags)
		},
	}

	f := command.Flags()
	f.StringVar(&flags.id, "id", "", "The proposal id (lowercase letters, digits and dashes)")
	f.StringVar(&flags.title, "title", "", "The proposal's title")
	f.StringVar(&flags.kind, "type", manifest.TypeVisual, "The proposal type: visual")
	f.StringVar(&flags.before, "before", "", "The loopback URL of the preview before the change")
	f.StringVar(&flags.after, "after", "", "The loopback URL of the preview after the change")
	f.StringVar(&flags.summary, "summary", "", "What the reviewer will see and what to check, in plain language "+
		"(required, at most 8000 UTF-8 bytes); leave out revision IDs, commit SHAs, ADR numbers, file paths and "+
		"test results")
	f.StringVar(&flags.rationale, "rationale", "",
		"Why it changes, in a sentence or two (for example, the feedback it answers)")
	f.StringVar(&flags.harness, "harness", "", "Required submitting harness ID (e.g. omp)")
	f.StringVar(
		&flags.mockupBefore,
		"mockup-before",
		"",
		"A static mockup of the before side (a directory with index.html)",
	)
	f.StringVar(
		&flags.mockupAfter,
		"mockup-after",
		"",
		"A static mockup of the after side (a directory with index.html)",
	)
	f.StringSliceVar(&flags.covered, "covered", nil,
		"Repository paths the approval is bound to: each path of the repository's rule (default: the whole repository)")
	f.StringVar(&flags.out, "out", "", "A new bundle directory (default: under ~/.cache/hep/approvals)")

	return command
}

// validate checks the flags before anything is read; values are not echoed.
func (flags *captureFlags) validate() ([2]*url.URL, error) {
	var urls [2]*url.URL

	switch {
	case !manifest.IsProposalID(flags.id):
		return urls, exit.New(exit.Usage, "--id is a proposal id: lowercase letters, digits and dashes (at most 80)")
	case flags.kind != manifest.TypeVisual:
		return urls, exit.New(exit.Usage, "--type must be visual")
	case strings.TrimSpace(flags.title) == "" || len(flags.title) > maxTitle:
		return urls, exit.New(exit.Usage, fmt.Sprintf("--title is required (at most %d bytes)", maxTitle))
	case strings.TrimSpace(flags.rationale) == "" || len(flags.rationale) > maxProse:
		return urls, exit.New(exit.Usage, fmt.Sprintf("--rationale is required (at most %d bytes)", maxProse))
	}

	submission := manifest.Manifest{Summary: flags.summary, Harness: flags.harness}
	if err := submission.ValidateSubmission(); err != nil {
		return urls, exit.With(exit.Usage, err)
	}

	for i, raw := range []string{flags.before, flags.after} {
		u, err := url.Parse(raw)
		if raw == "" || err != nil || !capture.Loopback(u) {
			return urls, exit.New(exit.Usage, "--before and --after are http(s) loopback URLs without credentials "+
				"(127.0.0.1, localhost or [::1])")
		}

		urls[i] = u
	}

	if len(flags.covered) == 0 {
		flags.covered = []string{"."}
	}

	for _, p := range flags.covered {
		if p != "." && (p != path.Clean(p) || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") ||
			strings.Contains(p, `\`)) {
			return urls, exit.New(exit.Usage, "--covered is a clean repository-relative path (\".\" is the root)")
		}
	}

	slices.Sort(flags.covered)
	flags.covered = slices.Compact(flags.covered)

	return urls, nil
}

func runCapture(env *Env, cmd *cobra.Command, envName string, flags captureFlags) (err error) {
	urls, err := flags.validate()
	if err != nil {
		return err
	}

	run, err := newApprovalsRun(env, cmd, envName)
	if err != nil {
		return err
	}

	ctx := cmd.Context()

	head, top, git, err := run.captureRepository(ctx, flags.covered)
	if err != nil {
		return err
	}

	repository, err := approvals.Repository(ctx, git)
	if err != nil {
		return exit.With(exit.Blocked, err)
	}

	covered, err := approvals.CoveredTrees(ctx, git, head, flags.covered)
	if err != nil {
		return captureError(err)
	}

	workspace, err := run.client.Workspace(ctx)
	if err != nil {
		return apiError(err)
	}

	base, err := run.checkProofs(ctx, urls, "", head)
	if err != nil {
		return err
	}

	proof, err := git(ctx, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	if err != nil || strings.TrimSpace(string(proof)) != base {
		return exit.New(
			exit.Blocked,
			"the --before preview's commit "+base+" is not in this repository; fetch it first",
		)
	}

	out, err := run.bundleDir(flags)
	if err != nil {
		return err
	}

	writer, err := approvals.NewBundleWriter(out)
	if err != nil {
		return bundleError(err)
	}

	// A refused capture leaves no bundle behind, so --out can be used again.
	defer func() {
		if err != nil {
			err = errors.Join(err, writer.Discard())
		} else {
			err = writer.Close()
		}
	}()

	m := &manifest.Manifest{
		Schema: manifest.Schema, WorkspaceID: workspace, ProposalID: flags.id, Type: manifest.TypeVisual,
		Title: flags.title, Summary: flags.summary, Rationale: flags.rationale, Harness: flags.harness,
		Source: manifest.Source{Repository: repository, Base: base, Commit: head, Covered: covered},
	}

	if m.CaptureEnv.Browser, m.Captures, err = run.render(ctx, writer, urls); err != nil {
		return err
	}

	m.CaptureEnv.Tool, m.CaptureEnv.DeviceScale, m.CaptureEnv.ReducedMotion = "hep/"+version.Current().Version, 1, true

	for side, dir := range map[string]string{manifest.SideBefore: flags.mockupBefore, manifest.SideAfter: flags.mockupAfter} {
		if dir == "" {
			continue
		}

		mockup, err := writer.PutMockup(run.abs(dir), side)
		if err != nil {
			return bundleError(err)
		}

		m.Mockups = append(m.Mockups, mockup)
	}

	slices.SortFunc(m.Mockups, func(a, b manifest.Mockup) int { return strings.Compare(b.Side, a.Side) })

	bundle, err := writer.Finish(m)
	if err != nil {
		return bundleError(err)
	}

	// Both builds must still serve their recorded commits, and the candidate
	// must still match HEAD, up to the moment the bundle is published.
	err = run.unchanged(ctx, git, base, head, flags.covered, urls,
		[]string{inside(top, writer.Stage()), inside(top, writer.Dir())})
	if err != nil {
		return err
	}

	if err = writer.Publish(); err != nil {
		return bundleError(err)
	}

	return run.printCapture(captureReport{
		ProposalID: flags.id, Revision: bundle.Revision, Bundle: writer.Dir(), Commit: head, Captures: len(m.Captures),
		Mockups: len(m.Mockups),
	})
}

// captureRepository is HEAD, the repository's top level and git there, with
// no uncommitted change under the covered paths.
func (r *approvalsRun) captureRepository(
	ctx context.Context, covered []string,
) (head, top string, git approvals.Git, err error) {
	head, git, err = r.head(ctx)
	if err != nil {
		return "", "", nil, err
	}

	out, err := git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", nil, exit.With(exit.Blocked, errors.New("hep cannot find the top of this repository"))
	}

	top = strings.TrimSpace(string(out))
	git = approvals.ExecGit(r.env.Source, top)

	dirty, err := approvals.Dirty(ctx, git, covered)
	if err != nil {
		return "", "", nil, err
	}

	if len(dirty) > 0 {
		return "", "", nil, captureError(approvals.DirtyError(dirty))
	}

	return head, top, git, nil
}

// inside is dir relative to top with a trailing slash when dir is inside
// the repository at top, else "".
func inside(top, dir string) string {
	rel, err := filepath.Rel(top, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}

	return filepath.ToSlash(rel) + "/"
}

// checkProofs pins the before preview on the first read and checks both
// previews against their respective commits on the final read.
func (r *approvalsRun) checkProofs(ctx context.Context, urls [2]*url.URL, base, head string) (string, error) {
	client := http.DefaultClient
	if r.env.Approvals != nil && r.env.Approvals.Preview != nil {
		client = r.env.Approvals.Preview
	}

	for i, u := range urls {
		commit, err := capture.BuildProof(ctx, client, u)
		if err != nil {
			return "", captureError(err)
		}

		if i == 0 {
			if base != "" && commit != base {
				return "", exit.New(exit.Blocked, fmt.Sprintf(
					"the --before preview now serves commit %s, not the recorded before commit %s", commit, base))
			}

			base = commit
		} else if commit != head {
			return "", exit.New(exit.Blocked, fmt.Sprintf(
				"the --after preview serves commit %s, not HEAD %s: rebuild and restart it from HEAD", commit, head))
		}
	}

	return base, nil
}

// render takes the eight captures and stores them in the bundle.
func (r *approvalsRun) render(
	ctx context.Context, writer *approvals.BundleWriter, urls [2]*url.URL,
) (product string, captures []manifest.Capture, err error) {
	browser, err := r.browser(ctx)
	if err != nil {
		return "", nil, err
	}

	defer func() { err = errors.Join(err, browser.Close()) }()

	captures = make([]manifest.Capture, 0, 2*len(capture.Viewports)*len(capture.Themes))

	for _, viewport := range capture.Viewports {
		for _, theme := range capture.Themes {
			for i, side := range []string{manifest.SideBefore, manifest.SideAfter} {
				shot, err := browser.Shoot(ctx, urls[i], viewport, theme)
				if err != nil {
					return "", nil, captureError(fmt.Errorf("%s %s %s: %w", side, viewport.Name, theme, err))
				}

				// The api stores a capture only as a PNG of its viewport's size.
				if w, h, ok := approvals.PNGSize(shot); !ok || w != viewport.Width || h != viewport.Height {
					return "", nil, exit.New(exit.Failure, fmt.Sprintf("the %s %s %s screenshot is not a %dx%d PNG",
						side, viewport.Name, theme, viewport.Width, viewport.Height))
				}

				ref, err := writer.Put(shot)
				if err != nil {
					return "", nil, bundleError(err)
				}

				captures = append(captures, manifest.Capture{
					Side: side, Viewport: viewport.Name, Theme: theme, Width: viewport.Width, Height: viewport.Height,
					Artifact: ref,
				})
			}
		}
	}

	return browser.Product(), captures, nil
}

// browser starts the person's Chrome.
func (r *approvalsRun) browser(ctx context.Context) (capture.Browser, error) {
	if r.env.Approvals != nil && r.env.Approvals.Browser != nil {
		return r.env.Approvals.Browser(ctx)
	}

	path, err := capture.FindChrome(r.env.Source.Get(chromeVariable), exec.LookPath)
	if err != nil {
		return nil, exit.With(exit.Blocked, err)
	}

	chrome, err := capture.Launch(ctx, path, capture.ChromeEnv(r.env.Source.Get))
	if err != nil {
		return nil, exit.With(exit.Blocked, err)
	}

	return chrome, nil
}

// unchanged refuses a capture during which HEAD, the covered paths or a
// preview's build changed.
func (r *approvalsRun) unchanged(
	ctx context.Context, git approvals.Git, base, head string, covered []string, urls [2]*url.URL, owned []string,
) error {
	// The proofs first: the repository checks are the last thing before the
	// bundle is published, so nothing that changes meanwhile goes unseen.
	if _, err := r.checkProofs(ctx, urls, base, head); err != nil {
		return err
	}

	now, err := approvals.Head(ctx, git)
	if err != nil {
		return err
	}

	if now != head {
		return exit.New(exit.Conflict, "HEAD moved during the capture; capture again")
	}

	dirty, err := approvals.Dirty(ctx, git, covered)
	if err != nil {
		return err
	}

	// The bundle this capture writes is not a change to the covered code.
	dirty = slices.DeleteFunc(dirty, func(p string) bool {
		return slices.ContainsFunc(
			owned,
			func(prefix string) bool { return prefix != "" && strings.HasPrefix(p, prefix) },
		)
	})

	if len(dirty) > 0 {
		return exit.With(exit.Conflict, fmt.Errorf("the covered paths changed during the capture: %w",
			approvals.DirtyError(dirty)))
	}

	return nil
}

// bundleDir is --out, or a new directory under hep's cache.
func (r *approvalsRun) bundleDir(flags captureFlags) (string, error) {
	if flags.out != "" {
		return r.abs(flags.out), nil
	}

	cache, err := r.env.Source.CacheHome()
	if err != nil {
		return "", exit.With(exit.Usage, fmt.Errorf("%w; or pass --out", err))
	}

	return filepath.Join(cache, "hep", "approvals", flags.id+"-"+r.now().UTC().Format("20060102T150405.000Z")), nil
}

func (r *approvalsRun) abs(dir string) string {
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}

	return filepath.Join(r.cwd, dir)
}

func (r *approvalsRun) printCapture(report captureReport) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	_, err := fmt.Fprintf(r.out(), "Captured %s at %s: %d captures, %d mockups\nRevision: %s\nBundle: %s\n"+
		"Next: hep approvals propose %s\n", report.ProposalID, report.Commit, report.Captures, report.Mockups,
		report.Revision, report.Bundle, gateway.ShellQuote(report.Bundle))

	return err
}

// captureError gives a refused capture its exit code.
func captureError(err error) error {
	if errors.Is(err, approvals.ErrCapture) || errors.Is(err, capture.ErrRefused) {
		return exit.With(exit.Blocked, err)
	}

	return err
}
