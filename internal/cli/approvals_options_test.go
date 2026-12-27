package cli_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
	"github.com/hepdevorg/hep-cli/pkg/approvals/manifest"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (f *approvalsFixture) optionArgs(extra ...string) ([]string, *atomic.Pointer[string]) {
	args, commit := f.captureArgs(extra...)
	i := slices.Index(args, "--after")
	args[i], args[i+1] = "--options", filepath.Join(f.home, "study", "options.json")

	return args, commit
}

func TestApprovalsCaptureOptionsAndPropose(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	dir := filepath.Join(f.home, "study")
	args, head := f.optionArgs("--mockup-before", filepath.Join(dir, "original"))
	wide, compact := f.preview(head), f.preview(head)
	f.write(filepath.Join(dir, "options.json"), fmt.Sprintf(`[
		{"id":"wide","label":"Wide layout","after":%q,"mockup_after":"wide"},
		{"id":"compact","label":"Compact","description":"One row per item","after":%q,"mockup_after":"compact"}
	]`, wide, compact))

	for _, name := range []string{"original", "wide", "compact"} {
		f.write(filepath.Join(dir, name, "index.html"), "<p>"+name+"</p>")
	}

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture options: exit %d, %s", code, stderr)
	}

	out := filepath.Join(f.home, "capture")
	bundle := openCaptured(t, out)

	if _, stderr, code := f.run("approvals", "propose", out, "--policy", policyID); code != 0 {
		t.Fatalf("propose options: exit %d, %s", code, stderr)
	}

	var submitted struct {
		Manifest manifest.Manifest `json:"manifest"`
	}

	for _, call := range f.received() {
		if call.method == "PUT" && strings.Contains(call.path, "/revisions/") {
			decodeInto(t, string(call.body), &submitted)
		}
	}

	m := submitted.Manifest
	if len(m.Options) != 2 || m.Options[0].ID != "wide" || m.Options[0].Label != "Wide layout" ||
		m.Options[1].ID != "compact" || m.Options[1].Description != "One row per item" {
		t.Fatalf("submitted options out of order or lost metadata: %+v", m.Options)
	}

	if len(m.Captures) != 12 || len(m.Mockups) != 3 || f.blobs.Load() != 17 || f.proofs.Load() != 6 {
		t.Fatalf(
			"submitted %d captures, %d mockups, %d blobs, %d build proofs",
			len(m.Captures),
			len(m.Mockups),
			f.blobs.Load(),
			f.proofs.Load(),
		)
	}

	hosts := map[string]string{
		"":        f.browser.hosts()[0],
		"wide":    strings.TrimPrefix(wide, "http://"),
		"compact": strings.TrimPrefix(compact, "http://"),
	}
	for _, c := range m.Captures {
		want := pngBytes(c.Width, c.Height, hosts[c.OptionID]+" "+c.Viewport+" "+c.Theme)
		if (c.OptionID == "") != (c.Side == "before") || c.Artifact != manifest.ArtifactPrefix+sum(want) {
			t.Fatalf("capture bound to wrong preview: %+v", c)
		}
	}

	for _, mockup := range m.Mockups {
		name := mockup.OptionID
		if name == "" {
			name = "original"
		}

		if (name == "original") != (mockup.Side == "before") || len(mockup.Files) != 2 ||
			mockup.Files[0].Artifact != manifest.ArtifactPrefix+
				sum([]byte(`<script src="hep-point.js"></script><p>`+name+"</p>")) {
			t.Fatalf("mockup bound to wrong option: %+v", mockup)
		}
	}

	for _, replace := range [][2]string{{"Wide layout", "Long layout"}, {"One row per item", "Two rows"}} {
		raw := strings.Replace(string(bundle.Raw), replace[0], replace[1], 1)
		if _, revision, err := manifest.Canonical([]byte(raw)); err != nil || revision == bundle.Revision {
			t.Errorf("changing %q did not change the revision: %v", replace[0], err)
		}
	}
}

// Catches a flag landing on the wrong design, and letters that differ from
// the ones the console shows.
func TestApprovalsCaptureLetteredOptions(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, head := f.captureArgs("--mockup-before", filepath.Join(f.home, "original"))
	i := slices.Index(args, "--after")
	args = slices.Delete(args, i, i+2)
	wide, compact := f.preview(head), f.preview(head)

	for _, name := range []string{"original", "compact"} {
		f.write(filepath.Join(f.home, name, "index.html"), "<p>"+name+"</p>")
	}

	args = append(args,
		"--option", "A", "--label", "Wide layout", "--after", wide,
		"--option", "b", "--after", compact, "--mockup-after", filepath.Join(f.home, "compact"),
		"--label", "Compact", "--description", "Recommended: one row per item")

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture lettered options: exit %d, %s", code, stderr)
	}

	m := openCaptured(t, filepath.Join(f.home, "capture")).Manifest
	if want := []manifest.Option{
		{ID: "a", Label: "Wide layout"}, {ID: "b", Label: "Compact", Description: "Recommended: one row per item"},
	}; !slices.Equal(m.Options, want) {
		t.Fatalf("options %+v, want %+v", m.Options, want)
	}

	hosts := map[string]string{
		"": f.browser.hosts()[0], "a": strings.TrimPrefix(wide, "http://"), "b": strings.TrimPrefix(compact, "http://"),
	}
	for _, c := range m.Captures {
		want := pngBytes(c.Width, c.Height, hosts[c.OptionID]+" "+c.Viewport+" "+c.Theme)
		if c.Artifact != manifest.ArtifactPrefix+sum(want) {
			t.Errorf("capture bound to the wrong design: %+v", c)
		}
	}

	if len(m.Captures) != 12 || len(m.Mockups) != 2 || m.Mockups[1].OptionID != "b" {
		t.Errorf("%d captures and mockups %+v; want 12, and one for B", len(m.Captures), m.Mockups)
	}
}

// Catches a design going missing or a flag being ignored without a word,
// and a refusal that prints a URL.
func TestApprovalsCaptureLetteredOptionsRefuses(t *testing.T) {
	t.Parallel()

	const a, b = "http://localhost:1", "http://localhost:2"

	one := []string{"--option", "A", "--label", "First", "--after", a}
	two := append(slices.Clone(one), "--option", "B", "--label", "Second", "--after", b)

	for name, tc := range map[string]struct {
		flags []string
		want  string
	}{
		"one design":           {one, "2 to 6"},
		"a letter is skipped":  {append(slices.Clone(one), "--option", "C", "--label", "Third", "--after", b), "next one is B"},
		"a letter is repeated": {append(slices.Clone(one), "--option", "A", "--label", "Again", "--after", b), "next one is B"},
		"a word for a letter":  {[]string{"--option", "wide"}, "next one is A"},
		"a seventh design": {[]string{
			"--option", "A", "--option", "B", "--option", "C", "--option", "D", "--option", "E", "--option", "F", "--option", "G",
		}, "at most 6"},
		"no label":                  {append(slices.Clone(one), "--option", "B", "--after", b), "--option"},
		"no preview":                {append(slices.Clone(one), "--option", "B", "--label", "Second"), "after for b"},
		"a label before any option": {append([]string{"--label", "First"}, two...), "describes the --option or --screen before it"},
		"a preview before any":      {append([]string{"--after", "http://secret@localhost"}, two...), "go after the --option"},
		"two previews for a design": {append(slices.Clone(two), "--after", "http://secret@localhost"), "twice for option B"},
		"a file as well":            {append(slices.Clone(two), "--options", "options.json"), "use one of them"},
		"the same name":             {append(slices.Clone(one), "--option", "B", "--label", "first", "--after", b), "--option"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newApprovalsFixture(t)
			args, _ := f.captureArgs()
			i := slices.Index(args, "--after")

			_, stderr, code := f.run(append(slices.Delete(args, i, i+2), tc.flags...)...)
			if code != int(exit.Usage) || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "secret") {
				t.Errorf("exit %d, %s; want a usage error with %q and no URL", code, stderr, tc.want)
			}

			if len(f.received()) != 0 {
				t.Error("invalid designs reached the API")
			}
		})
	}
}

func TestApprovalsOptionsEvidenceDigestBindsArtifactsToChoices(t *testing.T) {
	t.Parallel()

	m := manifest.Manifest{
		Captures: []manifest.Capture{
			{
				Side:     "after",
				OptionID: "compact",
				Viewport: "desktop",
				Theme:    "light",
				Artifact: manifest.ArtifactPrefix + sum([]byte("a")),
			},
			{
				Side:     "after",
				OptionID: "wide",
				Viewport: "desktop",
				Theme:    "light",
				Artifact: manifest.ArtifactPrefix + sum([]byte("b")),
			},
		},
		Mockups: []manifest.Mockup{
			{Side: "after", OptionID: "compact", Name: "after", Entry: "index.html", Files: []manifest.MockupFile{
				{Path: "index.html", Artifact: manifest.ArtifactPrefix + sum([]byte("html"))},
			}},
		},
	}

	digest, err := m.EvidenceDigest()
	if err != nil {
		t.Fatal(err)
	}

	slices.Reverse(m.Captures)

	if reordered, err := m.EvidenceDigest(); err != nil || reordered != digest {
		t.Errorf("reordering artifact records changed the digest: %v", err)
	}

	m.Captures[0].OptionID, m.Captures[1].OptionID = "compact", "wide"

	if swapped, err := m.EvidenceDigest(); err != nil || swapped == digest {
		t.Errorf("swapping option captures did not change the digest: %v", err)
	}

	m.Captures[0].OptionID, m.Captures[1].OptionID = "wide", "compact"
	m.Mockups[0].OptionID = "wide"

	if moved, err := m.EvidenceDigest(); err != nil || moved == digest {
		t.Errorf("moving an interactive mockup did not change the digest: %v", err)
	}
}

func TestApprovalsCaptureNamesTheBrokenOptionWithoutItsDirectory(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, head := f.optionArgs()
	f.write(filepath.Join(f.home, "study", "options.json"), fmt.Sprintf(`[
		{"id":"first","label":"Wide layout","after":%q},
		{"id":"compact","label":"Compact","after":%q,"mockup_after":"private-directory"}
	]`, f.preview(head), f.preview(head)))

	_, stderr, code := f.run(args...)
	if code == 0 || !strings.Contains(stderr, "compact") || !strings.Contains(stderr, "mockup_after") ||
		strings.Contains(stderr, "--mockup-after") || strings.Contains(stderr, "private-directory") {
		t.Fatalf("missing option mockup: exit %d, %s", code, stderr)
	}
}

func TestApprovalsCaptureOptionsRefusesAmbiguousInput(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, _ := f.optionArgs()
	file := filepath.Join(f.home, "study", "options.json")

	const valid = `[{"id":"a","label":"First","after":"http://localhost:1"},{"id":"b","label":"Second","after":"http://localhost:2"}]`

	for _, raw := range []string{
		`[]`, `null`, `[{"id":"a","label":"Only","after":"http://localhost:1"}]`,
		strings.Replace(valid, `"b"`, `"a"`, 1),
		strings.Replace(valid, `"Second"`, `"First"`, 1),
		strings.Replace(valid, `"b"`, `"../b"`, 1),
		strings.Replace(valid, `"b"`, `"b","id":"c"`, 1),
		strings.Replace(valid, `"b"`, `"b","mockup":"ignored"`, 1),
		strings.Replace(valid, `http://localhost:2`, `https://secret.example`, 1),
		strings.Replace(valid, `http://localhost:2`, `http://secret@localhost`, 1),
		strings.Replace(valid, `http://localhost:2`, ``, 1),
	} {
		f.write(file, raw)

		if _, stderr, code := f.run(
			args...); code != int(exit.Usage) || !strings.Contains(stderr, "--options") ||
			strings.Contains(stderr, "secret") {
			t.Errorf("input %s: exit %d, %s", raw, code, stderr)
		}
	}

	f.write(file, valid)

	for _, flag := range []string{"--after", "--mockup-after"} {
		if _, stderr, code := f.run(
			append(args, flag, "http://localhost")...); code != int(exit.Usage) ||
			!strings.Contains(stderr, "--options") {
			t.Errorf("mixed mode %s: exit %d, %s", flag, code, stderr)
		}
	}

	if len(f.received()) != 0 || f.proofs.Load() != 0 {
		t.Fatal("invalid choices reached the API or previews")
	}
}

func TestApprovalsCaptureOptionsRechecksLastPreview(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, head := f.optionArgs()

	var last atomic.Pointer[string]
	last.Store(&f.commit)
	f.write(filepath.Join(f.home, "study", "options.json"), fmt.Sprintf(`[
		{"id":"a","label":"A","after":%q},{"id":"b","label":"B","after":%q}
	]`, f.preview(head), f.preview(&last)))

	other := strings.Repeat("e", 40)
	f.browser = &fakeBrowser{during: func() { last.Store(&other) }}

	if _, stderr, code := f.run(args...); code != int(exit.Blocked) || !strings.Contains(stderr, "not HEAD") {
		t.Fatalf("changed last preview: exit %d, %s", code, stderr)
	}

	if _, err := os.Stat(filepath.Join(f.home, "capture")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refusal left a bundle: %v", err)
	}
}

func TestApprovalsOptionsRejectIncompleteEvidenceBeforeUpload(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	args, head := f.optionArgs()
	f.write(filepath.Join(f.home, "study", "options.json"), fmt.Sprintf(`[
		{"id":"a","label":"A","after":%q},{"id":"b","label":"B","after":%q}
	]`, f.preview(head), f.preview(head)))

	if _, stderr, code := f.run(args...); code != 0 {
		t.Fatalf("capture: exit %d, %s", code, stderr)
	}

	f.received()

	out := filepath.Join(f.home, "capture")
	m := openCaptured(t, out).Manifest
	m.Captures = m.Captures[:len(m.Captures)-1]

	raw, err := sonic.ConfigStd.MarshalToString(m)
	if err != nil {
		t.Fatal(err)
	}

	f.write(filepath.Join(out, manifest.BundleManifest), raw)

	if _, stderr, code := f.run("approvals", "propose", out); code != int(exit.Usage) ||
		!strings.Contains(stderr, "captures") || len(f.received()) != 0 {
		t.Fatalf("propose incomplete options: exit %d, %s", code, stderr)
	}
}

func TestApprovalsStatusSeparatesHistoricalChoiceFromLiveWinner(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	revision := f.revision()
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+revision] = `{"revision":"` + revision +
		`","verdict":"superseded","current":false,"previously_approved_option_id":"wide"}`

	stdout, stderr, code := f.run("approvals", "status", proposalID, "--revision", revision)
	if code != 0 || !strings.Contains(stdout, "Previously approved option: wide") ||
		strings.Contains(stdout, "Winning option:") {
		t.Fatalf("historical status: exit %d, %s %s", code, stdout, stderr)
	}
}

func TestApprovalsOptionsNeverReportAnEarlierWinner(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	revision := f.revision()
	proposal := "GET /v1/proposals/" + proposalID
	f.answers[proposal] = `{"id":"` + proposalID + `","current_revision":"` + revision + `","verdict":"approved","winning_option_id":"wide",
		"revisions":[{"revision":"` + revision + `","verdict":"approved","winning_option_id":"wide"}]}`
	f.answers[proposal+"/revisions/"+revision] = `{"proposal_id":"` + proposalID + `","revision":"` + revision + `","current":true,
		"verdict":"pending","evidence_state":"intact","tally":{"verdict":"pending","option_votes":{"wide":1,"compact":1}},
		"decisions":[{"decision":"approved","decider_name":"Ana","option_id":"wide"}]}`
	f.waits = []string{`{"revision":"` + revision + `","verdict":"approved","winning_option_id":"wide"}`}

	stdout, stderr, code := f.run("approvals", "status", proposalID, "--json")
	if code != 0 || strings.Contains(stdout, "winning_option_id") || decodeJSON(t, stdout)["verdict"] != "pending" {
		t.Fatalf("status retained an earlier winner: exit %d, %s %s", code, stdout, stderr)
	}

	stdout, stderr, code = f.run("approvals", "wait", proposalID, "--revision", revision, "--json")
	if code != int(exit.Waiting) || strings.Contains(stdout, "winning_option_id") ||
		decodeJSON(t, stdout)["verdict"] != "pending" {
		t.Fatalf("wait retained an earlier winner: exit %d, %s %s", code, stdout, stderr)
	}
}

func TestApprovalsOptionsStatusWaitAndCodeGate(t *testing.T) {
	t.Parallel()

	f := newApprovalsFixture(t)
	revision := f.revision()
	proposal := "GET /v1/proposals/" + proposalID
	f.answers[proposal] = `{"id":"` + proposalID + `","current_revision":"` + revision + `","verdict":"pending","revisions":[{"revision":"` + revision + `","verdict":"pending"}]}`
	f.answers[proposal+"/revisions/"+revision] = `{"proposal_id":"` + proposalID + `","revision":"` + revision + `","current":true,
		"verdict":"approved","evidence_state":"intact","winning_option_id":"compact",
		"options":[{"id":"wide","label":"Two columns"},{"id":"compact","label":"One column"}],
		"tally":{"verdict":"approved","winning_option_id":"compact","option_votes":{"wide":0,"compact":1},"approvals":1},
		"decisions":[{"decision":"approved","decider_name":"Ana","option_id":"wide"},
		{"decision":"approved","decider_name":"Ana","option_id":"compact"}]}`
	f.waits = []string{`{"revision":"` + revision + `","verdict":"approved","winning_option_id":"wide"}`}

	for _, args := range [][]string{
		{"approvals", "status", proposalID},
		{"approvals", "status", proposalID, "--revision", revision},
		{"approvals", "wait", proposalID, "--revision", revision},
	} {
		stdout, stderr, code := f.run(args...)
		if code != 0 || !strings.Contains(stdout, "Winning option: compact") ||
			!strings.Contains(stdout, "option wide") {
			t.Errorf("%v: exit %d, %s %s", args, code, stdout, stderr)
		}

		stdout, stderr, code = f.run(append(args, "--json")...)
		if code != 0 {
			t.Fatalf("%v --json: exit %d, %s", args, code, stderr)
		}

		var report struct {
			WinningOptionID string          `json:"winning_option_id"`
			Decisions       []hepa.Decision `json:"decisions"`
			Tally           hepa.Tally      `json:"tally"`
		}

		decodeInto(t, stdout, &report)

		if args[1] == "status" && report.Tally.OptionVotes["compact"] != 1 {
			t.Errorf("status discarded the option vote tally: %s", stdout)
		}

		if len(args) == 3 {
			var status struct {
				Revision hepa.Revision `json:"revision"`
			}

			decodeInto(t, stdout, &status)
			report.Decisions = status.Revision.Decisions

			if options := status.Revision.Options; len(options) != 2 || options[1].ID != report.WinningOptionID ||
				options[1].Label != "One column" {
				t.Errorf("cannot resolve the winning ID to its declared label: %s", stdout)
			}
		}

		if report.WinningOptionID != "compact" || len(report.Decisions) != 2 ||
			report.Decisions[0].OptionID != "wide" || report.Decisions[1].OptionID != "compact" {
			t.Errorf("%v --json: lost winner or votes: %s", args, stdout)
		}
	}

	for _, call := range f.received() {
		if strings.HasSuffix(call.path, "/gate") {
			t.Error("waiting for a design choice requested a code gate")
		}
	}

	gate := strings.Replace(
		f.gateEntry(proposalID, "implementation_required", "intact"),
		"{",
		`{"has_options":true,`,
		1,
	)
	f.answers[proposal+"/gate"] = `{"proposals":[` + gate + `]}`
	f.answers["GET /v1/gate"] = `{"proposals":[` + gate + `,` + f.gateEntry("implemented", "approved", "intact") + `]}`

	for _, args := range [][]string{{"approvals", "check", proposalID}, {"approvals", "check", "--pr", "1"}} {
		stdout, stderr, code := f.run(args...)
		if code != int(exit.Rejected) || !strings.Contains(stdout, "capture --id "+proposalID) {
			t.Errorf("%v accepted a design choice: exit %d, %s %s", args, code, stdout, stderr)
		}
	}
}
