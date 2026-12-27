package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"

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
	mockupBefore, mockupAfter, options, out                     string
	covered                                                     []string
	designs                                                     designFlags
}

// choice reports whether the capture offers several designs.
func (flags *captureFlags) choice() bool {
	return flags.options != "" || len(flags.designs.designs) != 0 || slices.ContainsFunc(flags.designs.screens,
		func(s screenPreview) bool { return len(s.designs) != 0 })
}

// Each preview supplies four captures and optionally one interactive mockup.
// Only the option metadata and artifact associations go into the manifest.
type capturePreview struct {
	url                              *url.URL
	side, screenID, optionID, mockup string
}

type capturePlan struct {
	previews []capturePreview
	options  []manifest.Option
	screens  []manifest.Screen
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
		Short: "Capture a visual change, several screens or named design options into a local bundle",
		Long: "Render the before and after previews (desktop 1440x1000 and mobile 390x844, light and dark) in " +
			"your installed Chrome or Chromium (" + chromeVariable + " names another; Chrome " +
			strconv.Itoa(capture.MinChromeMajor) + " or later) and write a bundle that `hep approvals propose` " +
			"submits. Use --after for one change. For a design choice, give each design with --option A --label … " +
			"--after …, --option B …, or all of them in a file with --options. When several screens change together, give each with " +
			"--screen basket --label … --before … --after …, --screen checkout …; the reviewer approves or sends back " +
			"each, and all of them must be approved. Designs of one screen go after it with --option. " +
			"Every preview must use a loopback URL whose server answers GET " + capture.BuildProofPath +
			` with {"commit": "<full commit ID, 40 or 64 hex>"}. The before preview names a commit in the local repository; ` +
			"every after preview must name HEAD. Pages may load nothing but loopback URLs, without redirects. The covered " +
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
	flags.designs.register(f, &flags.before, &flags.after, &flags.mockupBefore, &flags.mockupAfter)
	f.StringVar(&flags.options, "options", "", "JSON file, in place of --option: 2–6 ordered options with id, label, "+
		"after (loopback URL), optional description and mockup_after (directory relative to the file)")
	f.StringVar(&flags.summary, "summary", "", "What the reviewer will see and what to check, in plain language "+
		"(required, at most 8000 UTF-8 bytes); leave out revision IDs, commit SHAs, ADR numbers, file paths and "+
		"test results")
	f.StringVar(&flags.rationale, "rationale", "",
		"Why it changes, in a sentence or two (for example, the feedback it answers)")
	f.StringVar(&flags.harness, "harness", "", "Required submitting harness ID (e.g. omp)")
	f.StringSliceVar(&flags.covered, "covered", nil,
		"Repository paths the approval is bound to: each path of the repository's rule (default: the whole repository)")
	f.StringVar(&flags.out, "out", "", "A new bundle directory (default: under ~/.cache/hep/approvals)")

	return command
}

// validate checks the flags before anything is read; values are not echoed.
func (flags *captureFlags) validate(cmd *cobra.Command) error {
	switch {
	case flags.designs.err != nil:
		return flags.designs.err
	case !manifest.IsProposalID(flags.id):
		return exit.New(exit.Usage, "--id is a proposal id: lowercase letters, digits and dashes (at most 80)")
	case flags.kind != manifest.TypeVisual:
		return exit.New(exit.Usage, "--type must be visual")
	case strings.TrimSpace(flags.title) == "" || len(flags.title) > maxTitle:
		return exit.New(exit.Usage, fmt.Sprintf("--title is required (at most %d bytes)", maxTitle))
	case strings.TrimSpace(flags.rationale) == "" || len(flags.rationale) > maxProse:
		return exit.New(exit.Usage, fmt.Sprintf("--rationale is required (at most %d bytes)", maxProse))
	case len(flags.designs.screens) != 0 && (flags.options != "" || flags.before != "" || flags.after != "" ||
		flags.mockupBefore != "" || flags.mockupAfter != ""):
		return exit.New(exit.Usage, "with --screen, every --before, --after, mockup and --option goes after the "+
			"screen it belongs to, and --options cannot be used")
	case cmd.Flags().Changed("options") && flags.options == "":
		return exit.New(exit.Usage, "--options requires a JSON file")
	case flags.options != "" && len(flags.designs.designs) != 0:
		return exit.New(exit.Usage, "--options and --option both name the designs; use one of them")
	case flags.options != "" && (cmd.Flags().Changed("after") || cmd.Flags().Changed("mockup-after")):
		return exit.New(exit.Usage, "--options replaces --after and --mockup-after")
	case len(flags.designs.designs) != 0 && (flags.after != "" || flags.mockupAfter != ""):
		return exit.New(exit.Usage, "--after and --mockup-after go after the --option they belong to")
	}

	submission := manifest.Manifest{Summary: flags.summary, Harness: flags.harness}
	if err := submission.ValidateSubmission(); err != nil {
		return exit.With(exit.Usage, err)
	}

	if len(flags.covered) == 0 {
		flags.covered = []string{"."}
	}

	for _, p := range flags.covered {
		if p != "." && (p != path.Clean(p) || path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") ||
			strings.Contains(p, `\`)) {
			return exit.New(exit.Usage, "--covered is a clean repository-relative path (\".\" is the root)")
		}
	}

	slices.Sort(flags.covered)
	flags.covered = slices.Compact(flags.covered)

	return nil
}

func previewURL(raw, source string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || !capture.Loopback(u) {
		return nil, exit.New(exit.Usage, source+" must be an http(s) loopback URL without credentials "+
			"(127.0.0.1, localhost or [::1])")
	}

	return u, nil
}

func (flags *captureFlags) plan(env *Env) (capturePlan, error) {
	var plan capturePlan

	if len(flags.designs.screens) != 0 {
		return flags.planScreens()
	}

	before, err := previewURL(flags.before, "--before")
	if err != nil {
		return plan, err
	}

	shared := capturePreview{url: before, side: manifest.SideBefore, mockup: flags.mockupBefore}

	if !flags.choice() {
		after, err := previewURL(flags.after, "--after")
		if err != nil {
			return plan, err
		}

		plan.previews = []capturePreview{shared, {url: after, side: manifest.SideAfter, mockup: flags.mockupAfter}}

		return plan, nil
	}

	choices, err := flags.choices(env)
	if err != nil {
		return plan, err
	}

	plan.options = make([]manifest.Option, len(choices))
	for i, choice := range choices {
		plan.options[i] = choice.Option
	}

	if err := manifest.ValidateOptions(plan.options); err != nil {
		return plan, exit.With(exit.Usage, fmt.Errorf("%s: %w", flags.source(), err))
	}

	plan.previews = make([]capturePreview, 1, 1+len(choices))
	plan.previews[0] = shared

	for _, choice := range choices {
		after, err := previewURL(choice.After, flags.source()+": after for "+choice.ID)
		if err != nil {
			return plan, err
		}

		plan.previews = append(plan.previews, capturePreview{
			url: after, side: manifest.SideAfter, optionID: choice.ID, mockup: choice.MockupAfter,
		})
	}

	return plan, nil
}

// planScreens previews every screen: before, then after or each design.
func (flags *captureFlags) planScreens() (capturePlan, error) {
	var plan capturePlan

	for _, screen := range flags.designs.screens {
		before, err := previewURL(screen.before, "--before of screen "+screen.ID)
		if err != nil {
			return plan, err
		}

		plan.previews = append(plan.previews, capturePreview{
			url: before, side: manifest.SideBefore, screenID: screen.ID, mockup: screen.mockupBefore,
		})

		if len(screen.designs) == 0 {
			after, err := previewURL(screen.after, "--after of screen "+screen.ID)
			if err != nil {
				return plan, err
			}

			plan.previews = append(plan.previews, capturePreview{
				url: after, side: manifest.SideAfter, screenID: screen.ID, mockup: screen.mockupAfter,
			})
		} else if screen.after != "" || screen.mockupAfter != "" {
			return plan, exit.New(exit.Usage, "--after and --mockup-after of screen "+screen.ID+
				" go after the --option they belong to")
		}

		for _, design := range screen.designs {
			after, err := previewURL(design.After, "--after of option "+design.ID+" of screen "+screen.ID)
			if err != nil {
				return plan, err
			}

			screen.Options = append(screen.Options, design.Option)
			plan.previews = append(plan.previews, capturePreview{
				url:      after,
				side:     manifest.SideAfter,
				screenID: screen.ID,
				optionID: design.ID,
				mockup:   design.MockupAfter,
			})
		}

		plan.screens = append(plan.screens, screen.Screen)
	}

	if err := manifest.ValidateScreens(plan.screens); err != nil {
		return plan, exit.With(exit.Usage, fmt.Errorf("--screen: %w", err))
	}

	return plan, nil
}

// source is the flag that named the designs.
func (flags *captureFlags) source() string {
	if flags.options != "" {
		return "--options"
	}

	return "--option"
}

// choices are the designs to choose from, their mockups' paths resolved.
func (flags *captureFlags) choices(env *Env) ([]hepa.OptionPreview, error) {
	if flags.options == "" {
		return flags.designs.designs, nil
	}

	name, err := env.path(flags.options)
	if err != nil {
		return nil, exit.New(exit.Usage, "cannot resolve the --options file")
	}

	choices, err := readOptionPreviews(name)
	if err != nil {
		return nil, err
	}

	for i, choice := range choices {
		if dir := choice.MockupAfter; dir != "" && !filepath.IsAbs(dir) {
			choices[i].MockupAfter = filepath.Join(filepath.Dir(name), dir)
		}
	}

	return choices, nil
}

func readOptionPreviews(name string) ([]hepa.OptionPreview, error) {
	file, err := os.OpenInRoot(filepath.Dir(name), filepath.Base(name))
	if err != nil {
		return nil, exit.New(exit.Usage, "cannot open the --options file")
	}

	data, err := io.ReadAll(io.LimitReader(file, manifest.MaxSize+1))
	if errors.Join(err, file.Close()) != nil {
		return nil, exit.New(exit.Usage, "cannot read the --options file")
	}

	if len(data) > manifest.MaxSize {
		return nil, exit.New(exit.Usage, "--options file exceeds 1 MiB")
	}

	choices, err := hepa.ParseOptionPreviews(data)
	if err != nil {
		return nil, exit.With(exit.Usage, fmt.Errorf("--options: %w", err))
	}

	return choices, nil
}

func runCapture(env *Env, cmd *cobra.Command, envName string, flags captureFlags) (err error) {
	if err := flags.validate(cmd); err != nil {
		return err
	}

	plan, err := flags.plan(env)
	if err != nil {
		return err
	}

	if !flags.choice() {
		if warning := choiceWarning(flags.summary + "\n" + flags.rationale); warning != "" {
			env.warnOnce(cmd.ErrOrStderr())(warning)
		}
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

	base, err := run.checkProofs(ctx, plan.previews, "", head)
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
		Source:  manifest.Source{Repository: repository, Base: base, Commit: head, Covered: covered},
		Options: plan.options, Screens: plan.screens,
	}

	if m.CaptureEnv.Browser, m.Captures, err = run.render(ctx, writer, plan.previews); err != nil {
		return err
	}

	m.CaptureEnv.Tool, m.CaptureEnv.DeviceScale, m.CaptureEnv.ReducedMotion = "hep/"+version.Current().Version, 1, true

	for _, preview := range plan.previews {
		if preview.mockup == "" {
			continue
		}

		mockup, err := writer.PutMockup(run.abs(preview.mockup), preview.side, preview.screenID, preview.optionID)
		if err != nil {
			return bundleError(err)
		}

		m.Mockups = append(m.Mockups, mockup)
	}

	bundle, err := writer.Finish(m)
	if err != nil {
		return bundleError(err)
	}

	// Every build must still serve its recorded commit up to publication.
	err = run.unchanged(ctx, git, base, head, flags.covered, plan.previews,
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

// checkProofs pins before on the first read and checks every preview again
// on the final read.
func (r *approvalsRun) checkProofs(ctx context.Context, previews []capturePreview, base, head string) (string, error) {
	client := http.DefaultClient
	if r.env.Approvals != nil && r.env.Approvals.Preview != nil {
		client = r.env.Approvals.Preview
	}

	for _, preview := range previews {
		commit, err := capture.BuildProof(ctx, client, preview.url)
		if err != nil {
			return "", captureError(err)
		}

		if preview.side == manifest.SideBefore {
			if base != "" && commit != base {
				return "", exit.New(exit.Blocked, fmt.Sprintf(
					"the --before preview now serves commit %s, not the recorded before commit %s", commit, base))
			}

			base = commit
		} else if commit != head {
			source := "--after"
			if preview.optionID != "" {
				source = "option " + preview.optionID
			}

			if preview.screenID != "" {
				source += " of screen " + preview.screenID
			}

			return "", exit.New(exit.Blocked, fmt.Sprintf(
				"the %s preview serves commit %s, not HEAD %s: rebuild and restart it from HEAD", source, commit, head))
		}
	}

	return base, nil
}

// render captures every preview at each viewport and theme.
func (r *approvalsRun) render(
	ctx context.Context, writer *approvals.BundleWriter, previews []capturePreview,
) (product string, captures []manifest.Capture, err error) {
	browser, err := r.browser(ctx)
	if err != nil {
		return "", nil, err
	}

	defer func() { err = errors.Join(err, browser.Close()) }()

	captures = make([]manifest.Capture, 0, len(previews)*len(capture.Viewports)*len(capture.Themes))

	for _, viewport := range capture.Viewports {
		for _, theme := range capture.Themes {
			for _, preview := range previews {
				side := preview.side
				if preview.screenID != "" {
					side = preview.screenID + " " + side
				}

				shot, err := browser.Shoot(ctx, preview.url, viewport, theme)
				if err != nil {
					return "", nil, captureError(fmt.Errorf("%s %s %s: %w", side, viewport.Name, theme, err))
				}

				// The api stores a capture only as a PNG of its viewport's size.
				if w, h, ok := approvals.PNGSize(shot.PNG); !ok || w != viewport.Width || h != viewport.Height {
					return "", nil, exit.New(exit.Failure, fmt.Sprintf("the %s %s %s screenshot is not a %dx%d PNG",
						side, viewport.Name, theme, viewport.Width, viewport.Height))
				}

				ref, err := writer.Put(shot.PNG)
				if err != nil {
					return "", nil, bundleError(err)
				}

				parts, err := writer.Put(shot.Parts)
				if err != nil {
					return "", nil, bundleError(err)
				}

				captures = append(captures, manifest.Capture{
					Side:     preview.side,
					Viewport: viewport.Name,
					Theme:    theme,
					Width:    viewport.Width,
					Height:   viewport.Height,
					Artifact: ref,
					Parts:    parts,
					OptionID: preview.optionID,
					ScreenID: preview.screenID,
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
	ctx context.Context,
	git approvals.Git,
	base, head string,
	covered []string,
	previews []capturePreview,
	owned []string,
) error {
	// The proofs first: the repository checks are the last thing before the
	// bundle is published, so nothing that changes meanwhile goes unseen.
	if _, err := r.checkProofs(ctx, previews, base, head); err != nil {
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
		"Next: %s\n", report.ProposalID, report.Commit, report.Captures, report.Mockups,
		report.Revision, report.Bundle, commandHint(r.cmd, "hep approvals propose "+gateway.ShellQuote(report.Bundle)))

	return err
}

// captureError gives a refused capture its exit code.
func captureError(err error) error {
	if errors.Is(err, approvals.ErrCapture) || errors.Is(err, capture.ErrRefused) {
		return exit.With(exit.Blocked, err)
	}

	return err
}
