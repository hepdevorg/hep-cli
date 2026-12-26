package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	hepa "github.com/hepdevorg/hep-cli/pkg/approvals"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// listenFor is how long after its last submission a proposal's answers
	// are listened for.
	listenFor = 14 * 24 * time.Hour
	// keepSessions is how long a session's file, or a person's screenshot,
	// is kept after its last use.
	keepSessions = 30 * 24 * time.Hour
	// maxTold is how often a session is told of an answer it doesn't read:
	// once by each run of its harness, in case one ended before it read.
	maxTold = 3
	// maxRead bounds the answers a session remembers it read.
	maxRead = 500
	// sessionLockWait bounds the wait for another hep that writes the file.
	sessionLockWait = 5 * time.Second
)

var (
	sessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{7,63}$`)
	// ompSession is a session's file or directory in omp and Pi,
	// <time>_<session>; a subagent's file lies in its session's directory.
	ompSession = regexp.MustCompile(`_([0-9a-f]{8}-[0-9a-f-]{27})(\.jsonl)?$`)
)

// agentSessions names the agent sessions hep runs in: Claude Code's, and
// omp's or Pi's. One harness can run inside another, and both are named.
// A subagent's proposal belongs to the session a person talks to.
func agentSessions(source config.Source) []string {
	var sessions []string

	if id := source.Get("CLAUDE_CODE_SESSION_ID"); sessionID.MatchString(id) {
		sessions = append(sessions, id)
	}

	id := source.Get("PI_SESSION_ID")

	for part := range strings.SplitSeq(filepath.ToSlash(source.Get("PI_SESSION_FILE")), "/") {
		if match := ompSession.FindStringSubmatch(part); match != nil {
			id = match[1]

			break
		}
	}

	if sessionID.MatchString(id) && !slices.Contains(sessions, id) {
		sessions = append(sessions, id)
	}

	return sessions
}

// sessionProposal is a proposal the session submitted.
type sessionProposal struct {
	// At is when the session last submitted it.
	At time.Time `json:"at"`
	// Revisions are the ones the session submitted, each with the time of
	// the last decision on it that `wait` or `status` showed the session.
	Revisions map[string]time.Time `json:"revisions"`
	ID        string               `json:"id"`
}

// toldAnswer is how often the session was told of an answer, and by the
// listener of which harness process last (0 for none).
type toldAnswer struct {
	Times   int `json:"times"`
	Process int `json:"process,omitempty"`
}

// sessionLog is what one agent session proposed in one environment, and
// which answers it was told of and has read.
type sessionLog struct {
	Told      map[string]toldAnswer `json:"told,omitempty"`
	Proposals []sessionProposal     `json:"proposals"`
	Read      []string              `json:"read,omitempty"`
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

// untold reports an answer the session wasn't told of yet, or only by a run of
// its harness that is over. An agent that chose not to read it isn't nagged.
func (l *sessionLog) untold(answer *hepa.Answer, process int) bool {
	told := l.Told[answer.ID]

	return l.unread(answer) && told.Times < maxTold && (told.Times == 0 || process == 0 || told.Process != process)
}

// sessionFile is where session's log in the environment is kept.
type sessionFile struct{ path string }

func approvalsStateDir(source config.Source) (string, error) {
	dir, err := source.StateHome()

	return filepath.Join(dir, "hep", "approvals"), err
}

func openSession(source config.Source, profile gateway.Profile, session string) (sessionFile, error) {
	dir, err := approvalsStateDir(source)

	return sessionFile{filepath.Join(dir, "sessions", profile.StoreName()+"-"+session+".json")}, err
}

func (f sessionFile) read() (*sessionLog, error) {
	log := &sessionLog{}

	body, err := credentials.ReadPrivateFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return log, nil
	}

	if err != nil {
		return nil, err
	}

	if sonic.Unmarshal(body, log) != nil {
		return nil, errors.New(f.path + " is not a record of an agent session")
	}

	return log, nil
}

// update changes the log under the file's lock, as another hep of the same
// session may be writing it.
func (f sessionFile) update(change func(log *sessionLog)) error {
	release, err := gateway.LockFile(f.path+".lock", "recording an agent session", sessionLockWait)
	if err != nil {
		return err
	}
	defer release()

	log, err := f.read()
	if err != nil {
		return err
	}

	change(log)

	body, err := sonic.Marshal(log)
	if err != nil {
		return err
	}

	return credentials.WritePrivateFile(f.path, body)
}

// remember records that the agent session hep runs in proposed revision, so
// it hears the answers. The proposal is submitted by now: a failure is a
// warning.
func (r *approvalsRun) remember(id, revision string) {
	for _, session := range agentSessions(r.env.Source) {
		file, err := openSession(r.env.Source, r.profile, session)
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

	forgetOldSessions(r.env.Source, r.now())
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
		file, err := openSession(r.env.Source, r.profile, session)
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

// forgetOldSessions removes the files of sessions and screenshots unused for
// keepSessions.
func forgetOldSessions(source config.Source, now time.Time) {
	dir, err := approvalsStateDir(source)
	if err != nil {
		return
	}

	for _, name := range []string{"sessions", "images"} {
		entries, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil {
			continue
		}

		for _, entry := range entries {
			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() &&
				now.Sub(info.ModTime()) > keepSessions {
				//nolint:errcheck,gosec // A file that stays costs only its space; the next proposal tries again.
				os.Remove(filepath.Join(dir, name, entry.Name()))
			}
		}
	}
}
