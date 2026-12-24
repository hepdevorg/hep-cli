package cli

import (
	"fmt"
	"net/url"
	"path"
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

// The patterns and normalization below follow Brain's (brains#90,
// internal/api/reference.go and item_evidence.go), so hep refuses before
// sending only what Brain would refuse, and counts a reference once however
// it is spelled.
var (
	evidenceCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
	evidenceIssue  = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
	evidenceEntry  = regexp.MustCompile(`^[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}@[1-9][0-9]{0,18}$`)
	// evidenceRun is a check run's number, alone or after /runs/ in its address.
	evidenceRun = regexp.MustCompile(`(?:^|/runs/)([1-9][0-9]*)(?:/|$)`)
	// evidenceGitHubName is a repository as Brain keeps a GitHub one.
	evidenceGitHubName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$`)
	evidenceScheme     = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://`)
	evidencePort       = regexp.MustCompile(`^[0-9]+(/|$)`)
	// evidenceGitHubWork are the pages of a repository that have a type of
	// their own and are never a link.
	evidenceGitHubWork = regexp.MustCompile(
		`^/[^/]+/[^/]+/(commit|commits|pull|pulls|issues|actions|runs|checks|blob|tree|raw)/`,
	)
	// evidenceField is a field Brain names in an evidence refusal.
	evidenceField = regexp.MustCompile(`^(?:considered\[[0-9]{1,2}\]\.)?evidence(?:\[[0-9]{1,2}\](?:\.[a-z]{1,10})?)?$`)
)

// errBrainNoEvidence stops a capture whose evidence Brain can't take: Brain
// refused the request whole, as a Brain from before evidence does.
var errBrainNoEvidence = exit.New(exit.Blocked, "Brain refused this capture as a request it doesn't take, and "+
	"nothing was saved. Most likely this Brain can't record evidence yet: hep never sends a capture without the "+
	"evidence you gave. Capture once Brain takes evidence, or leave evidence out yourself to capture without it.")

// brainEvidenceFields is what each piece of evidence takes, for --help.
const brainEvidenceFields = "Each piece of evidence takes type, ref and supports (one sentence, at most 512 " +
	"bytes, on how it backs this), repo for commit, pr, issue, file, check_run and command (person_statement, " +
	"link and entry take none), and optionally url and at (when it happened, an RFC 3339 time such as " +
	"2026-12-23T10:00:00Z). By type, ref is:\n" +
	"  commit            the full 40-character hash; repo is owner/name on GitHub\n" +
	"  pr, issue         its number; repo is owner/name on GitHub\n" +
	"  file              path@commit with the full hash; repo is owner/name on GitHub\n" +
	"  check_run         the run's number, or its address ending in /runs/<number>; repo is owner/name on GitHub\n" +
	"  command           the identifier of the run, without spaces; repo names any repository\n" +
	"  person_statement  the session of the person's statement\n" +
	"  link              an https address without a query or fragment, in url or ref; not a GitHub page " +
	"that has a type of its own\n" +
	"  entry             id@revision of a Brain entry"

// brainEvidenceHelp is what counts as evidence, for every refusal.
const brainEvidenceHelp = "Each piece is a checkable reference (commit, pr, issue, file, check_run, command, " +
	"person_statement, link or entry) and one sentence in supports on how it backs the proposal."

func givenEvidenceText(text string, limit int) bool {
	return len(text) <= limit && utf8.ValidString(text) && strings.TrimSpace(text) != "" &&
		!strings.ContainsFunc(text, unicode.IsControl)
}

// givenEvidenceLink is a public https address: no query, fragment or
// credentials.
func givenEvidenceLink(address string) bool {
	link, err := url.Parse(address)

	return err == nil && givenEvidenceText(address, 512) && link.Scheme == "https" && link.Hostname() != "" &&
		link.User == nil && link.RawQuery == "" && link.Fragment == "" && !strings.HasSuffix(address, "?") &&
		!strings.HasSuffix(address, "#")
}

// evidenceHost is a host as Brain compares it.
func evidenceHost(host string) string {
	host = strings.TrimSuffix(strings.TrimPrefix(strings.ToLower(host), "www."), ".")
	if host == "ssh.github.com" {
		return "github.com"
	}

	return host
}

// evidenceAddress is a web address without what doesn't change where it leads.
func evidenceAddress(address string) string {
	link, err := url.Parse(strings.ToLower(address))
	if err != nil {
		return address
	}

	return strings.TrimSuffix(evidenceHost(link.Hostname())+path.Clean("/"+link.Path), "/")
}

// evidenceGitHubLink reports an address on GitHub that has a type of its own.
func evidenceGitHubLink(address string) bool {
	host, rest, _ := strings.Cut(evidenceAddress(address), "/")

	switch host {
	case "github.com":
		return evidenceGitHubWork.MatchString("/" + rest + "/")
	case "api.github.com", "raw.githubusercontent.com":
		return true
	}

	return false
}

// evidenceKind is the type that tells one cited thing from another: a command
// is also its check run, and GitHub numbers pull requests and issues in one
// series.
func evidenceKind(kind string) string {
	switch kind {
	case "command":
		return "check_run"
	case "issue":
		return "pr"
	}

	return kind
}

// evidenceRepo is a repository written the one way Brain compares it:
// owner/name on GitHub (from an address, an SSH remote or the API), host/path
// elsewhere, a bare name as it is.
func evidenceRepo(raw string) string {
	repo := strings.ToLower(strings.TrimSpace(raw))
	bare := evidenceScheme.ReplaceAllString(repo, "")

	if before, after, found := strings.Cut(bare, "@"); found && !strings.Contains(before, "/") {
		bare = after
	}

	bare = strings.TrimSuffix(strings.Trim(bare, "/"), ".git")

	cut := strings.IndexAny(bare, ":/")
	if cut < 0 || !strings.Contains(bare[:cut], ".") {
		return bare
	}

	host, rest := evidenceHost(bare[:cut]), bare[cut+1:]
	if bare[cut] == ':' {
		rest = strings.TrimPrefix(evidencePort.ReplaceAllString(rest, ""), "/")
	}

	switch host {
	case "github.com":
		return rest
	case "api.github.com":
		return strings.TrimPrefix(rest, "repos/")
	}

	return host + "/" + rest
}

// evidenceRef is what a reference is compared by: a pr's number from its
// address or "#12", a commit's hash from its address, a run's number, an
// entry without its revision, an address without what doesn't change it.
func evidenceRef(kind, raw string) string {
	ref := strings.ToLower(strings.TrimSpace(raw))

	switch evidenceKind(kind) {
	case "pr":
		ref = strings.TrimLeft(ref[strings.LastIndexByte(ref, '/')+1:], "#0")
	case "commit":
		ref = ref[strings.LastIndexByte(ref, '/')+1:]
	case "check_run":
		if found := evidenceRun.FindStringSubmatch(ref); found != nil {
			ref = found[1]
		}
	case "entry":
		ref, _, _ = strings.Cut(ref, "@")
	case "link":
		ref = evidenceAddress(ref)
	}

	return ref
}

// problem says what is wrong with the piece, in the words Brain would use.
func (e *brainGivenEvidence) problem() string {
	repo, ref := evidenceRepo(e.Repo), strings.TrimSpace(e.Ref)

	if !givenEvidenceText(e.Supports, 512) {
		return "supports: say in one sentence (at most 512 bytes) how this supports the proposal"
	}

	if e.At != "" {
		if _, err := time.Parse(time.RFC3339, e.At); err != nil {
			return "at: use an RFC 3339 time, such as 2026-12-23T10:00:00Z"
		}
	}

	if repo != "" && !givenEvidenceText(repo, 128) || ref != "" && !givenEvidenceText(ref, 512) {
		return "ref: use printable text within the limits"
	}

	switch e.Type {
	case "commit":
		if !evidenceCommit.MatchString(evidenceRef(e.Type, ref)) {
			return "ref: use the full 40-character commit hash"
		}
	case "pr", "issue":
		if !evidenceIssue.MatchString(evidenceRef(e.Type, ref)) {
			return "ref: use its number"
		}
	case "file":
		file, commit, _ := strings.Cut(ref, "@")
		if file == "" || strings.HasPrefix(file, "/") || !evidenceCommit.MatchString(strings.ToLower(commit)) {
			return "ref: use path@commit with the full commit hash"
		}
	case "check_run":
		if run := evidenceRef(e.Type, ref); !evidenceRun.MatchString(run) || strings.Contains(run, "/") {
			return "ref: use the run's number, or its address ending in /runs/<number>"
		}
	case "command":
		if strings.ContainsAny(ref, " \t") {
			return "ref: use the identifier of the run, without spaces"
		}
	case "person_statement":
		return e.restProblem(false, repo, ref)
	case "link":
		return e.linkProblem()
	case "entry":
		if !evidenceEntry.MatchString(ref) {
			return "ref: use id@revision of a Brain entry"
		}

		return ""
	default:
		return "type: use commit, pr, issue, file, check_run, command, person_statement, link or entry"
	}

	if e.Type != "command" && !evidenceGitHubName.MatchString(repo) {
		return "repo: use the owner/name of the repository on GitHub"
	}

	return e.restProblem(true, repo, ref)
}

func (e *brainGivenEvidence) restProblem(needsRepo bool, repo, ref string) string {
	switch {
	case needsRepo && repo == "":
		return "repo: name the repository"
	case ref == "":
		return "ref: is required"
	case e.URL != "" && !givenEvidenceLink(strings.TrimSpace(e.URL)) && e.addressGiven():
		return "url: use an https address without a query, a fragment or credentials"
	}

	return ""
}

// addressGiven reports whether Brain keeps the url as given; for a GitHub
// commit, pr, issue or file it builds its own and ignores it.
func (e *brainGivenEvidence) addressGiven() bool {
	switch e.Type {
	case "commit", "pr", "issue", "file":
		return false
	}

	return true
}

func (e *brainGivenEvidence) linkProblem() string {
	address := strings.TrimSpace(first(e.URL, e.Ref))
	if !givenEvidenceLink(address) {
		return "url: use an https address without a query, a fragment or credentials"
	}

	if evidenceGitHubLink(address) {
		return "type: send a GitHub commit, pull request, issue, file or run as its own type"
	}

	return ""
}

// key is the reference as Brain compares it, so one reference can't be given
// twice in a different spelling.
func (e *brainGivenEvidence) key() string {
	repo, ref := evidenceRepo(e.Repo), e.Ref

	switch e.Type {
	case "link":
		repo, ref = "", first(e.URL, e.Ref)
	case "entry":
		repo = ""
	}

	return evidenceKind(e.Type) + "\x00" + repo + "\x00" + evidenceRef(e.Type, ref)
}

// validateGivenEvidence checks the shape of the evidence at field: given
// (non-nil) means one to limit distinct, well-formed pieces. Absent is
// Brain's call.
func validateGivenEvidence(field string, pieces []brainGivenEvidence, limit int) error {
	if pieces == nil {
		return nil
	}

	if len(pieces) == 0 || len(pieces) > limit {
		return exit.New(exit.Usage, fmt.Sprintf("%s: give one to %d pieces of evidence. %s", field,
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

// brainRejectionNews is what lets a rejected entry come back; an owner or
// admin can also undo the rejection of an entry, never of a proposed change.
const (
	brainRejectionNews = "Send it again only with evidence that is new since the rejection: dated after it " +
		"in at, not cited for it before, and saying why it should come back."
	// brainProposalRejectionNews is stricter (brains#91 bc47eb0): the evidence
	// must be new to the entry and to every rejected request like it.
	brainProposalRejectionNews = "Ask again only with evidence that is new since the rejection: dated after it in " +
		"at, not cited for the entry or for any rejected request like this one, and not the entry itself."
	brainRejectionUndo  = " Otherwise leave it, or ask an owner or admin to undo the rejection."
	brainRejectionLeave = " Otherwise leave it."
)

// describeBrainRejection says who rejected an entry, or a proposed change to
// one, when and why, from the fields hep could check; Brain's reason is a
// person's words, escaped.
func describeBrainRejection(rejected *brainclient.Rejection, proposal bool) string {
	subject, who, when, why, show := "Rejected", "a person", "", "", ""
	if proposal {
		subject = "A proposed change was rejected"
	}

	if rejected != nil {
		if brainclient.ValidPath(rejected.Path) {
			subject += " " + rejected.Path
			if proposal {
				subject = "A change to " + rejected.Path + " was rejected"
			}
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
			read := "hep brain show"
			if proposal {
				read = "hep brain proposals show"
			}

			show = " Read it with `" + read + " " + rejected.ID + "`."
		}
	}

	return subject + " by " + who + when + why + "." + show
}

// errBrainRejected explains a capture or proposal refused because a person
// rejected the same before: who, when, why, and what would let it come back.
func errBrainRejected(rejected *brainclient.Rejection, proposal bool) error {
	next := brainRejectionUndo
	if proposal {
		next = brainRejectionLeave
	}

	news := brainRejectionNews
	if proposal {
		news = brainProposalRejectionNews
	}

	return exit.New(exit.Conflict, describeBrainRejection(rejected, proposal)+" Nothing was saved. "+news+next)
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
