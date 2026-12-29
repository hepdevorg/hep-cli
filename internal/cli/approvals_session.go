package cli

import (
	"fmt"
	"slices"
	"time"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"
)

const (
	// approvalsState names hepos Approvals' directory of local state, and
	// imagesDir the one in it for people's screenshots.
	approvalsState = "approvals"
	imagesDir      = "images"
	// listenFor is how long after its last submission a proposal's answers
	// are listened for.
	listenFor = 14 * 24 * time.Hour
	// maxRead bounds the answers a session remembers it read.
	maxRead = 500
)

// sessionProposal is a proposal the session submitted.
type sessionProposal struct {
	// At is when the session last submitted it.
	At time.Time `json:"at"`
	// Revisions are the ones the session submitted, each with the time of
	// the last decision on it that `wait` or `status` showed the session.
	Revisions map[string]time.Time `json:"revisions"`
	ID        string               `json:"id"`
}

// sessionLog is what one agent session proposed in one environment, and
// which answers it was told of and has read.
type sessionLog struct {
	Told      toldAnswers       `json:"told,omitempty"`
	Proposals []sessionProposal `json:"proposals"`
	Read      []string          `json:"read,omitempty"`
}

// listening names the proposals to ask about, last submitted first.
func (l *sessionLog) listening(now time.Time) []string {
	proposals := slices.Clone(l.Proposals)
	slices.SortStableFunc(proposals, func(a, b sessionProposal) int { return b.At.Compare(a.At) })

	var ids []string

	for _, proposal := range proposals {
		if now.Sub(proposal.At) < listenFor && len(ids) < hepa.MaxAnswerProposals {
			ids = append(ids, proposal.ID)
		}
	}

	return ids
}

// last is when the session last submitted something.
func (l *sessionLog) last() time.Time {
	var last time.Time

	for _, proposal := range l.Proposals {
		if proposal.At.After(last) {
			last = proposal.At
		}
	}

	return last
}

// unread reports an answer to what this session proposed that it hasn't read.
func (l *sessionLog) unread(answer *hepa.Answer) bool {
	at := slices.IndexFunc(l.Proposals, func(p sessionProposal) bool { return p.ID == answer.ProposalID })
	if at < 0 || slices.Contains(l.Read, answer.ID) {
		return false
	}

	shown, ours := l.Proposals[at].Revisions[answer.Revision]

	return ours && (answer.Decision == "" || answer.At.After(shown))
}

// remember records that the agent session hep runs in proposed revision, so
// it hears the answers. The proposal is submitted by now: a failure is a
// warning.
func (r *approvalsRun) remember(id, revision string) {
	for _, session := range agentSessions(r.env.Source) {
		file, err := openSession[sessionLog](r.env.Source, approvalsState, r.profile, session)
		if err == nil {
			err = file.update(func(log *sessionLog) {
				at := slices.IndexFunc(log.Proposals, func(p sessionProposal) bool { return p.ID == id })
				if at < 0 {
					log.Proposals = append(log.Proposals, sessionProposal{ID: id})
					at = len(log.Proposals) - 1
				}

				proposal := &log.Proposals[at]
				if proposal.Revisions == nil {
					proposal.Revisions = map[string]time.Time{}
				}

				proposal.At = r.now().UTC()

				if _, ours := proposal.Revisions[revision]; !ours {
					proposal.Revisions[revision] = time.Time{}
				}
			})
		}

		if err != nil {
			fmt.Fprintln(r.cmd.ErrOrStderr(), "warning: this session won't hear the answer by itself: "+err.Error())
		}
	}

	forgetOldFiles(r.env.Source, approvalsState, r.now(), sessionsDir, imagesDir)
}

// heard records the decisions a command just showed the session, so it isn't
// told of them again.
func (r *approvalsRun) heard(id, revision string, decisions []hepa.Decision) {
	var last time.Time

	for _, decision := range decisions {
		if decision.At.After(last) {
			last = decision.At
		}
	}

	if last.IsZero() {
		return
	}

	for _, session := range agentSessions(r.env.Source) {
		file, err := openSession[sessionLog](r.env.Source, approvalsState, r.profile, session)
		if err != nil {
			return
		}

		// Nothing was proposed here: there is no file, and none is made.
		if log, err := file.read(); err != nil || len(log.Proposals) == 0 {
			continue
		}

		//nolint:errcheck,gosec // Being told twice is the only loss, and the decision is on screen.
		file.update(func(log *sessionLog) {
			at := slices.IndexFunc(log.Proposals, func(p sessionProposal) bool { return p.ID == id })
			if at < 0 {
				return
			}

			if shown, ours := log.Proposals[at].Revisions[revision]; ours && last.After(shown) {
				log.Proposals[at].Revisions[revision] = last
			}
		})
	}
}
