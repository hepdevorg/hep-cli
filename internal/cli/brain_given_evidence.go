package cli

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// brainGivenEvidence is one piece of evidence an agent gives for what it proposes:
// a checkable reference and one sentence on how it supports the proposal.
// hep checks its shape and sends it as given; Brain judges it.
type brainGivenEvidence struct {
	Type     string `json:"type"`
	Repo     string `json:"repo,omitempty"`
	Ref      string `json:"ref,omitempty"`
	URL      string `json:"url,omitempty"`
	At       string `json:"at,omitempty"`
	Supports string `json:"supports"`
}

// maxGivenEvidence is how many pieces a proposal may carry; a contests
// judgment carries one fewer.
const maxGivenEvidence = 8

var (
	evidenceCommit = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	evidenceNumber = regexp.MustCompile(`^#?[1-9][0-9]{0,9}$`)
	// evidenceRun is a check run's number, which outgrows an issue's.
	evidenceRun   = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	evidenceEntry = regexp.MustCompile(`^[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}@[1-9][0-9]{0,18}$`)
	// evidenceGitHub is a GitHub commit, pull request, issue, file or run,
	// which has its own type and is never a link.
	evidenceGitHub = regexp.MustCompile(
		`(?i)^/[^/]+/[^/]+/(commit|commits|pull|pulls|issues|actions|runs|checks|blob|tree|raw)/`,
	)
	// evidenceRepo is a GitHub owner/name, as Brain keeps it.
	evidenceRepo = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$`)
	// evidenceField is a field Brain names in an evidence refusal.
	evidenceField = regexp.MustCompile(`^(?:considered\[[0-9]{1,2}\]\.)?evidence(?:\[[0-9]{1,2}\](?:\.[a-z]{1,10})?)?$`)
)

// errBrainNoEvidence stops a capture whose evidence Brain can't take: Brain
// refused the request whole, as a Brain from before evidence does.
var errBrainNoEvidence = exit.New(exit.Blocked, "Brain refused this capture as a request it doesn't take, and "+
	"nothing was saved. Most likely this Brain can't record evidence yet: hep never sends a capture without the "+
	"evidence you gave. Capture once Brain takes evidence, or leave evidence out yourself to capture without it.")

// brainEvidenceHelp is what counts as evidence, for every refusal.
const brainEvidenceHelp = "Each piece is a checkable reference (commit, pr, issue, file, check_run, command, " +
	"person_statement, link or entry) and one sentence in supports on how it backs the proposal."

func givenEvidenceText(text string, limit int) bool {
	return len(text) <= limit && utf8.ValidString(text) && strings.TrimSpace(text) != "" &&
		!strings.ContainsFunc(text, unicode.IsControl)
}

func givenEvidenceLink(address string) bool {
	link, err := url.Parse(address)

	return err == nil && givenEvidenceText(address, 512) && link.Scheme == "https" && link.Hostname() != "" &&
		link.User == nil && link.RawQuery == "" && link.Fragment == "" && !strings.HasSuffix(address, "?") &&
		!strings.HasSuffix(address, "#")
}

// problem says what is wrong with the piece, in the words Brain would use.
func (e *brainGivenEvidence) problem() string {
	if !givenEvidenceText(e.Supports, 512) {
		return "supports: say in one sentence (at most 512 bytes) how this supports the proposal"
	}

	if e.At != "" {
		if _, err := time.Parse(time.RFC3339, e.At); err != nil {
			return "at: use an RFC 3339 time, such as 2026-12-23T10:00:00Z"
		}
	}

	if e.Repo != "" && !givenEvidenceText(e.Repo, 160) || e.Ref != "" && !givenEvidenceText(e.Ref, 512) {
		return "ref: use printable text within the limits"
	}

	// Brain builds the address of a GitHub reference itself and ignores url.
	switch e.Type {
	case "check_run", "command", "person_statement":
		if e.URL != "" && !givenEvidenceLink(e.URL) {
			return "url: use an https address without a query, a fragment or credentials"
		}
	}

	repo, github := true, true

	switch e.Type {
	case "commit":
		if !evidenceCommit.MatchString(e.Ref) {
			return "ref: use the full 40-character commit hash"
		}
	case "pr", "issue":
		if !evidenceNumber.MatchString(e.Ref) {
			return "ref: use its number"
		}
	case "file":
		file, commit, _ := strings.Cut(e.Ref, "@")
		if file == "" || strings.HasPrefix(file, "/") || !evidenceCommit.MatchString(commit) {
			return "ref: use path@commit with the full commit hash"
		}
	case "check_run":
		if runNumber(e.Ref) == "" {
			return "ref: use the run's number, or its https address ending in /runs/<number>"
		}
	case "command":
		github = false

		if strings.ContainsAny(e.Ref, " \t") {
			return "ref: use the identifier of the run, without spaces"
		}
	case "person_statement":
		repo = false
	case "link":
		return e.linkProblem()
	case "entry":
		if !evidenceEntry.MatchString(e.Ref) {
			return "ref: use id@revision of a Brain entry"
		}

		return ""
	default:
		return "type: use commit, pr, issue, file, check_run, command, person_statement, link or entry"
	}

	switch {
	case repo && strings.TrimSpace(e.Repo) == "":
		return "repo: name the repository (owner/name)"
	case repo && github && !evidenceRepo.MatchString(e.repo()):
		return "repo: name the GitHub repository as owner/name"
	case strings.TrimSpace(e.Ref) == "":
		return "ref: is required"
	}

	return ""
}

// repo is the repository as Brain keeps it: owner/name, lower case.
func (e *brainGivenEvidence) repo() string {
	repo := strings.ToLower(strings.Trim(strings.TrimSpace(e.Repo), "/"))

	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(repo, "https://"), "github.com/"), ".git")
}

func (e *brainGivenEvidence) linkProblem() string {
	address := first(e.URL, e.Ref)

	link, err := url.Parse(address)
	if err != nil || !givenEvidenceLink(address) {
		return "url: use an https address without a query, a fragment or credentials"
	}

	host := strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(link.Hostname()), "www."), ".")
	if (host == "github.com" || host == "ssh.github.com") && evidenceGitHub.MatchString(link.Path) ||
		host == "api.github.com" || host == "raw.githubusercontent.com" {
		return "type: send a GitHub commit, pull request, issue, file or run as its own type"
	}

	return ""
}

// runNumber is a check run's number: the ref itself, or the end of its
// https address (…/runs/<n>). Empty when it is neither.
func runNumber(ref string) string {
	ref = strings.TrimSpace(ref)
	if link, err := url.Parse(ref); err == nil && link.Scheme == "https" {
		// …/runs/42/job/99, as `gh pr checks` prints it, is run 42.
		before, rest, found := strings.Cut(link.Path, "/runs/")
		if !found || before == "" {
			return ""
		}

		ref, _, _ = strings.Cut(rest, "/")
	}

	if !evidenceRun.MatchString(ref) {
		return ""
	}

	return ref
}

// key is the reference as Brain compares it, so one reference can't be given
// twice in a different spelling.
func (e *brainGivenEvidence) key() string {
	repo := e.repo()
	ref := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(e.Ref), "#"))

	switch e.Type {
	case "link":
		repo, ref = "", strings.TrimSuffix(strings.ToLower(first(e.URL, e.Ref)), "/")
	case "check_run":
		ref = runNumber(e.Ref)
	case "entry":
		// One entry counts once, whatever the revision.
		ref, _, _ = strings.Cut(ref, "@")
	}

	// A run is one reference however it ran; so are a pr and an issue with
	// one number.
	kind := e.Type

	switch kind {
	case "command":
		kind = "check_run"
	case "issue":
		kind = "pr"
	}

	return kind + "\x00" + repo + "\x00" + ref
}

// validateGivenEvidence checks the shape of the evidence at field: given
// (non-nil) means one to limit distinct, well-formed pieces. Absent is
// Brain's call.
func validateGivenEvidence(field string, pieces []brainGivenEvidence, limit int) error {
	if pieces == nil {
		return nil
	}

	if len(pieces) == 0 || len(pieces) > limit {
		return exit.New(exit.Usage, fmt.Sprintf("%s: give one to %d pieces of evidence, or leave it out. %s", field,
			limit, brainEvidenceHelp))
	}

	seen := make(map[string]int, len(pieces))

	for i := range pieces {
		at := fmt.Sprintf("%s[%d]", field, i)
		if problem := pieces[i].problem(); problem != "" {
			return exit.New(exit.Usage, at+"."+problem+". "+brainEvidenceHelp)
		}

		key := pieces[i].key()
		if earlier, repeated := seen[key]; repeated {
			return exit.New(exit.Usage, fmt.Sprintf("%s repeats %s[%d]: give each reference once", at, field, earlier))
		}

		seen[key] = i
	}

	return nil
}

// errBrainEvidence explains Brain's refusal of the evidence it was given, or
// asked for: which field, what counts, and that nothing was saved.
func errBrainEvidence(problem *brainclient.Problem) error {
	var fields []string

	for _, field := range problem.Fields {
		if evidenceField.MatchString(field) {
			fields = append(fields, field)
		}
	}

	where := ""
	if len(fields) > 0 {
		where = " (" + strings.Join(fields, ", ") + ")"
	}

	if problem.Code == "evidence_required" {
		return exit.New(exit.Usage, "Brain needs evidence for this proposal"+where+", and nothing was saved. Add "+
			"evidence: "+brainEvidenceHelp)
	}

	return exit.New(exit.Usage, "Brain refused the evidence"+where+", and nothing was saved. Correct it: "+
		brainEvidenceHelp+" A cited entry must be one everyone who reads this can open.")
}

// brainRejectionNews is what lets a rejected entry come back.
const brainRejectionNews = "Send it again only with evidence that is new since the rejection: dated after it " +
	"in at, not cited for it before, and saying why it should come back. Otherwise leave it, or ask an owner " +
	"or admin to undo the rejection."

// describeBrainRejection says who rejected an entry, when and why, from the
// fields hep could check; Brain's reason is a person's words, escaped.
func describeBrainRejection(rejected *brainclient.Rejection) string {
	what, who, when, why, show := "", "a person", "", "", ""

	if rejected != nil {
		if brainclient.ValidPath(rejected.Path) {
			what = " " + rejected.Path
		}

		if rejected.ByRole == "owner" || rejected.ByRole == "admin" {
			who = "a workspace " + rejected.ByRole
		}

		if at, err := time.Parse(time.RFC3339, rejected.At); err == nil {
			when = " on " + at.UTC().Format(time.DateOnly)
		}

		// The reason is a sentence of its own; its full stop ends ours.
		if reason := strings.TrimSpace(rejected.Reason); reason != "" && utf8.ValidString(reason) {
			why = ", saying: " + strings.TrimRight(terminalText(truncateUTF8(reason, 2048)), ".")
		}

		if brainclient.ValidID(rejected.ID) {
			show = " Read it with `hep brain show " + rejected.ID + "`."
		}
	}

	return "Rejected" + what + " by " + who + when + why + "." + show
}

// errBrainRejected explains a capture refused because a person rejected an
// entry at its path: who, when, why, and what would let it come back.
func errBrainRejected(rejected *brainclient.Rejection) error {
	return exit.New(exit.Conflict, describeBrainRejection(rejected)+" Nothing was saved. "+brainRejectionNews)
}

func truncateUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}

	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}

	return text[:limit] + "…"
}
