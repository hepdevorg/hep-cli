package registry

import (
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Version states that keep an artifact from being installed. blocked and
// revoked are the states a Registry that decides whole commits shows.
const (
	statePending  = "pending"
	stateRejected = "rejected"
	stateBlocked  = "blocked"
	stateRevoked  = "revoked"
)

const (
	reviewRequired = "review_required"
	// seriousConcern's detail is the kind of thing the skill does.
	seriousConcern = "serious_concern"
)

const (
	maxRefusalBody  = 1 << 20
	maxReasons      = 65 // The Registry records 64 and a note that it left some out.
	maxReasonText   = 300
	maxShownReasons = 3
)

// Reason is why the Registry has not approved an artifact version: its stable
// code, the repository path it concerns and a detail for people.
type Reason struct {
	Code   string `json:"code"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Refusal is an artifact version the Registry does not serve because it was
// refused or is not approved yet. Its texts are safe to show in a terminal.
type Refusal struct {
	Kind, Name string
	State      string
	Reasons    []Reason
	// Detail is the Registry's own sentence, shown when there are no reasons.
	Detail string
}

func newRefusal(state string, reasons []Reason, detail string) *Refusal {
	refusal := &Refusal{State: state, Detail: reasonText(detail)}

	for _, reason := range reasons[:min(len(reasons), maxReasons)] {
		if code := reasonText(reason.Code); code != "" {
			refusal.Reasons = append(refusal.Reasons, Reason{
				Code: code, Path: reasonText(reason.Path), Detail: reasonText(reason.Detail),
			})
		}
	}

	return refusal
}

// readRefusal is the refusal in a content answer's problem body, or nil when
// the body does not say the version's state (an older Registry).
func readRefusal(body io.Reader) *Refusal {
	var problem struct {
		State   string   `json:"state"`
		Detail  string   `json:"detail"`
		Reasons []Reason `json:"reasons"`
	}

	raw, err := io.ReadAll(io.LimitReader(body, maxRefusalBody+1))
	if err == nil && len(raw) <= maxRefusalBody && sonic.Unmarshal(raw, &problem) == nil && unapproved(problem.State) {
		return newRefusal(problem.State, problem.Reasons, problem.Detail)
	}

	return nil
}

func unapproved(state string) bool {
	switch state {
	case statePending, stateRejected, stateBlocked, stateRevoked:
		return true
	default:
		return false
	}
}

// reasonText is server text safe for a terminal, on one line and bounded.
func reasonText(text string) string {
	text = Printable(text)
	if utf8.RuneCountInString(text) <= maxReasonText {
		return text
	}

	return string([]rune(text)[:maxReasonText]) + "…"
}

func (r *Refusal) Error() string {
	var b strings.Builder

	separator := ": "

	switch {
	case r.State != statePending:
		b.WriteString("hepos Registry refused the " + r.Kind + " " + r.Name)
	case r.awaitsReview():
		b.WriteString("The " + r.Kind + " " + r.Name + " is waiting for review in hepos Registry")

		separator = "; "
	default:
		b.WriteString("The " + r.Kind + " " + r.Name + " is not approved yet in hepos Registry")
	}

	clauses := r.clauses()
	for _, clause := range clauses[:min(len(clauses), maxShownReasons)] {
		b.WriteString(separator + clause)

		separator = "; "
	}

	if more := len(clauses) - maxShownReasons; more > 0 {
		b.WriteString("; and " + strconv.Itoa(more) + " more (--json lists them)")
	}

	if len(r.Reasons) == 0 {
		switch {
		case r.Detail != "":
			b.WriteString(". Its answer: " + strings.TrimRight(r.Detail, "."))
		case r.State == stateRevoked:
			b.WriteString(": its approval was revoked")
		case r.State != statePending:
			b.WriteString(" and gave no reason")
		}
	}

	b.WriteByte('.')

	if next := r.next(); next != "" {
		b.WriteString(" " + next)
	}

	return b.String()
}

// Unwrap gives the exit code: waiting while a person must review the
// artifact, blocked otherwise.
func (r *Refusal) Unwrap() error {
	code := exit.Blocked
	if r.State == statePending && r.awaitsReview() {
		code = exit.Waiting
	}

	return &exit.Error{Code: code, Err: errors.New(r.Error())}
}

func (r *Refusal) awaitsReview() bool {
	return slices.ContainsFunc(r.Reasons, func(reason Reason) bool {
		return reason.Code == reviewRequired || reason.Code == "publisher_lookalike" ||
			reason.Code == "repository_replaced" || reason.Code == "disposable_source" ||
			reason.Code == "rejected_author" || reason.Code == "unmerged_source" || reason.Code == "repository_unreadable" ||
			reason.Code == seriousConcern || reason.Code == "advice_unavailable" || reason.Code == "too_large_to_read"
	})
}

// BeingRead reports whether all it waits for is that the Registry's models
// read it.
func (r *Refusal) BeingRead() bool {
	return r.State == statePending && len(r.Reasons) > 0 &&
		!slices.ContainsFunc(r.Reasons, func(reason Reason) bool { return reason.Code != "advice_pending" })
}

// clauses are the reasons in words, each once.
func (r *Refusal) clauses() []string {
	clauses := make([]string, 0, len(r.Reasons))

	for _, reason := range r.Reasons {
		if r.State == statePending && reason.Code == reviewRequired {
			continue // The sentence itself says so.
		}

		if clause := reason.clause(); !slices.Contains(clauses, clause) {
			clauses = append(clauses, clause)
		}
	}

	return clauses
}

// next is what the person can do, if anything.
func (r *Refusal) next() string {
	if r.State == statePending && r.awaitsReview() {
		return reasonWords[reviewRequired].next
	}

	for _, reason := range r.Reasons {
		if next := reasonWords[reason.Code].next; next != "" {
			return next
		}
	}

	if r.State == statePending {
		return "Run this command again once it is approved."
	}

	return ""
}

func (r Reason) clause() string {
	words, known := reasonWords[r.Code]
	if !known {
		words = reasonWord{text: "the reason is " + r.Code}
	}

	if r.Code == seriousConcern && r.Detail != "" {
		words.text = "AI models found that it " + doesWords(r.Detail)
	}

	clause := words.text
	if r.Detail != "" && !words.hideDetail {
		clause += " (" + r.Detail + ")"
	}

	if r.Path != "" && !words.hidePath {
		clause += ", in " + r.Path
	}

	return clause
}

// reasonWord is a reason code in words. hideDetail is for codes whose detail
// is another machine code, and hidePath for those about the whole artifact.
type reasonWord struct {
	text, next           string
	hideDetail, hidePath bool
}

const (
	askAdmin      = "Ask a workspace owner or admin if you need it."
	askDependency = "Ask a workspace owner or admin about that dependency, then run this command again."
)

// reasonWords are the Registry's reason codes a person can meet.
var reasonWords = map[string]reasonWord{
	// What every skill and agent file must satisfy.
	"skill_md_invalid":      {text: "its SKILL.md is not valid"},
	"frontmatter_invalid":   {text: "its header is not valid"},
	"frontmatter_missing":   {text: "it has no header"},
	"name_invalid":          {text: "its name is not valid"},
	"description_too_long":  {text: "its description is too long"},
	"license_too_long":      {text: "its license text is too long"},
	"too_many_files":        {text: "it has too many files", hidePath: true},
	"too_large":             {text: "it is too large", hidePath: true},
	"binary_file":           {text: "it has a binary file"},
	"not_utf8":              {text: "a file is not UTF-8 text"},
	"archive_file":          {text: "it has an archive file"},
	"compiled_python":       {text: "it has a compiled Python file"},
	"symlink":               {text: "it has a symbolic link that is not allowed"},
	"submodule":             {text: "it has a Git submodule"},
	"line_too_long":         {text: "a line is too long"},
	"whitespace_run":        {text: "it has too much blank space in a row"},
	"file_unreadable":       {text: "a file could not be read"},
	"invalid_path_encoding": {text: "a path is not valid"},
	"path_case_collision":   {text: "another path can overwrite its files"},
	"reasons_truncated":     {text: "it has more problems than hepos Registry lists", hidePath: true},

	// What an agent must also satisfy.
	"agent_invalid":              {text: "its definition is not valid"},
	"agent_id_invalid":           {text: "its ID is not valid"},
	"agent_id_mismatch":          {text: "its files disagree about its ID"},
	"agent_description_missing":  {text: "it has no description"},
	"agent_instructions_missing": {text: "it has no instructions"},
	"agent_ambiguous":            {text: "more than one file defines it"},

	// Policies, people and scans.
	"policy_denied": {
		text: "a workspace policy does not allow it", next: askAdmin, hideDetail: true, hidePath: true,
	},
	reviewRequired: {
		text: "it needs a review", hideDetail: true, hidePath: true,
		next: "Ask a workspace owner or admin to review it there, then run this command again.",
	},
	"rejected":        {text: "a reviewer rejected it", next: askAdmin, hidePath: true},
	"review_rejected": {text: "a reviewer rejected it", next: askAdmin, hidePath: true},
	"revoked":         {text: "its approval was revoked", next: askAdmin, hidePath: true},
	"publisher_lookalike": {
		text: "its owner's name looks like a verified author's, but it is not that author", hidePath: true,
	},
	"repository_replaced": {
		text: "its address now leads to a different repository than the one approved before", hidePath: true,
	},
	"disposable_source": {
		text: "it is published where anyone gets an address within minutes", hidePath: true,
	},
	"rejected_author": {
		text: "hepos's administrators found that its owner's account isn't who it says", hidePath: true,
	},
	"unmerged_source": {
		text: "it comes from a pull request, not from a branch of the repository", hidePath: true,
	},
	"repository_unreadable": {
		text: "GitHub could not say whose repository it is", hidePath: true,
	},
	"repository_unverified": {
		text: "hepos Registry could not check its repository yet", hidePath: true,
		next: "Run this command again in a few minutes.",
	},
	"scan_pending": {
		text: "its security scan has not finished", hidePath: true,
		next: "Run this command again when the scan has finished.",
	},
	"advice_pending": {
		text: "AI models are still reading it", hidePath: true, next: "Run this command again in a few minutes.",
	},
	"advice_unavailable": {
		text: "the AI models that read skills could not read it in time", hidePath: true,
	},
	seriousConcern:      {text: "AI models found something serious in it", hideDetail: true, hidePath: true},
	"too_large_to_read": {text: "it is too large for AI models to read", hidePath: true},

	// What an agent depends on.
	"dependency_revoked":   {text: "something it depends on was revoked", next: askAdmin, hidePath: true},
	"dependencies_pending": {text: "something it depends on is not approved", next: askDependency},
	"dependency_pending":   {text: "something it depends on is not approved", next: askDependency},
	"dependency_refused":   {text: "something it depends on was refused", next: askAdmin},
	"contains_pending": {
		text: "a skill or agent inside its folder is not approved",
		next: "Ask a workspace owner or admin about that one, then run this command again.",
	},
	"contains_refused": {
		text: "a skill or agent inside its folder was refused", next: askAdmin,
	},
	"closure_unresolved": {text: "hepos Registry has not checked what it depends on yet", hidePath: true},
	"closure_invalid":    {text: "what it depends on cannot be installed"},
}
