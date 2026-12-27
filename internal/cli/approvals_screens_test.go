package cli_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// screenArgs captures the screens flags name, without the one before and
// after of captureArgs.
func (f *approvalsFixture) screenArgs(flags ...string) []string {
	args, _ := f.captureArgs()

	i := slices.Index(args, "--before")

	return append(slices.Delete(args, i, i+4), flags...)
}

// Catches a screen's picture filed under another screen, its own before
// replaced by a shared one, and a design taken for the whole proposal's.
func TestApprovalsCaptureScreens(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	_, head := f.captureArgs()
	mockup := filepath.Join(f.home, "two-steps")
	f.write(filepath.Join(mockup, "index.html"), "<p>two</p>")

	if _, stderr, code := f.run(f.screenArgs(
		"--screen", "basket", "--label", "Basket", "--description", "The full price",
		"--before", f.preview(head), "--after", f.preview(head),
		"--screen", "checkout", "--label", "Checkout", "--before", f.preview(head),
		"--option", "A", "--label", "One page", "--after", f.preview(head),
		"--option", "B", "--label", "Two steps", "--after", f.preview(head), "--mockup-after", mockup,
	)...); code != 0 {
		t.Fatalf("capture screens: exit %d, %s", code, stderr)
	}

	m := openCaptured(t, filepath.Join(f.home, "capture")).Manifest
	if len(m.Options) != 0 || len(m.Screens) != 2 || m.Screens[0].Label != "Basket" ||
		m.Screens[0].Description != "The full price" || len(m.Screens[0].Options) != 0 ||
		len(m.Screens[1].Options) != 2 || m.Screens[1].Options[1].Label != "Two steps" {
		t.Fatalf("the manifest's screens: %+v", m.Screens)
	}

	pictures := map[string]int{}
	for _, c := range m.Captures {
		pictures[c.ScreenID+" "+c.Side+" "+c.OptionID]++
	}

	for _, want := range []string{
		"basket before ", "basket after ", "checkout before ", "checkout after a", "checkout after b",
	} {
		if pictures[want] != 4 || len(pictures) != 5 {
			t.Errorf("%q has %d pictures of %v", want, pictures[want], pictures)
		}
	}

	if len(m.Mockups) != 1 || m.Mockups[0].ScreenID != "checkout" || m.Mockups[0].OptionID != "b" {
		t.Errorf("the mockups: %+v", m.Mockups)
	}
}

// Catches flags that quietly go to the wrong screen, and a proposal the api
// would refuse after minutes of capturing.
func TestApprovalsCaptureScreensRefuses(t *testing.T) {
	t.Parallel()

	const before, after = "http://localhost:1", "http://localhost:2"

	screen := func(id, label string) []string {
		return []string{"--screen", id, "--label", label, "--before", before, "--after", after}
	}
	basket, checkout := screen("basket", "Basket"), screen("checkout", "Checkout")

	for name, tc := range map[string]struct {
		flags []string
		want  string
	}{
		"one screen":           {basket, "2 to 12"},
		"the same screen":      {slices.Concat(basket, screen("basket", "Other")), "repeats a screen"},
		"the same name":        {slices.Concat(basket, screen("checkout", "basket")), "repeats a screen"},
		"no before":            {slices.Concat(basket, []string{"--screen", "a", "--label", "A", "--after", after}), "--before of screen a"},
		"no after":             {slices.Concat(basket, []string{"--screen", "a", "--label", "A", "--before", before}), "--after of screen a"},
		"no label":             {slices.Concat(basket, []string{"--screen", "a", "--before", before, "--after", after}), "label"},
		"two afters":           {slices.Concat(basket, checkout, []string{"--after", "http://secret@localhost"}), "twice for screen checkout"},
		"a name for an ID":     {[]string{"--screen", "The basket"}, "short ID"},
		"a preview before any": {slices.Concat([]string{"--before", before}, basket, checkout), "goes after the screen"},
		"a design before any": {
			slices.Concat([]string{"--option", "A", "--label", "Wide", "--after", after}, basket),
			"goes after the --screen",
		},
		"one design": {
			slices.Concat(basket, checkout[:6], []string{"--option", "A", "--label", "Wide", "--after", after}), "2 to 6",
		},
		"an after beside designs": {
			slices.Concat(basket, checkout, []string{
				"--option", "A", "--label", "Wide", "--after", after, "--option", "B", "--label", "Slim", "--after", after,
			}),
			"go after the --option",
		},
		"a file of designs": {slices.Concat(basket, checkout, []string{"--options", "options.json"}), "--options cannot"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)

			_, stderr, code := f.run(f.screenArgs(tc.flags...)...)
			if code != int(exit.Usage) || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "secret") {
				t.Errorf("exit %d, %s; want a usage error with %q and no URL", code, stderr, tc.want)
			}
		})
	}
}

// Catches an agent never told which design was chosen of a screen, and a
// chosen design taken for approved code.
func TestApprovalsScreensTellTheChosenDesign(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	revision := f.revision()
	proposal := "GET /v1/proposals/" + proposalID
	f.answers[proposal] = `{"id":"` + proposalID + `","current_revision":"` + revision +
		`","verdict":"approved","revisions":[{"revision":"` + revision + `","verdict":"approved"}]}`
	f.answers[proposal+"/revisions/"+revision] = `{"proposal_id":"` + proposalID + `","revision":"` + revision +
		`","current":true,"verdict":"approved","evidence_state":"intact",
		"screens":[{"id":"basket","label":"Basket"},{"id":"checkout","label":"Checkout"}],
		"approved_screens":[{"id":"basket","decision":"approved"},{"id":"checkout","decision":"approved","option_id":"b"}],
		"decisions":[{"decision":"approved","decider_name":"Ana","comment":"Basket: approved",
		"screens":[{"id":"basket","decision":"approved"},{"id":"checkout","decision":"approved","option_id":"b"}]}]}`
	f.waits = []string{`{"revision":"` + revision + `","verdict":"approved"}`}

	for _, args := range [][]string{
		{"approvals", "status", proposalID},
		{"approvals", "wait", proposalID, "--revision", revision},
	} {
		if stdout, stderr, code := f.run(args...); code != 0 ||
			!strings.Contains(
				stdout,
				"Chosen design of checkout: b",
			) || strings.Contains(stdout, "Chosen design of basket") {
			t.Errorf("%v: exit %d, %s %s", args, code, stdout, stderr)
		}
	}

	stdout, stderr, code := f.run("approvals", "wait", proposalID, "--revision", revision, "--json")

	var report struct {
		Outcome         string                `json:"outcome"`
		ApprovedScreens []hepa.ScreenDecision `json:"approved_screens"`
	}

	decodeInto(t, stdout, &report)

	if code != 0 || !slices.Contains(report.ApprovedScreens,
		hepa.ScreenDecision{ID: "checkout", Decision: "approved", OptionID: "b"}) {
		t.Errorf("wait --json: exit %d, %s %s", code, stdout, stderr)
	}

	for _, call := range f.received() {
		if strings.HasSuffix(call.path, "/gate") {
			t.Error("waiting for the designs of screens requested a code gate")
		}
	}
}
