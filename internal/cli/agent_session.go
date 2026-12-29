package cli

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// keepSessions is how long a session's file, or a person's screenshot,
	// is kept after its last use.
	keepSessions = 30 * 24 * time.Hour
	// maxTold is how often a session is told of an answer it doesn't read:
	// once by each run of its harness, in case one ended before it read.
	maxTold = 3
	// sessionLockWait bounds the wait for another hep that writes the file.
	sessionLockWait = 5 * time.Second
	// sessionsDir holds a product's records of agent sessions, and the claims
	// of its listeners. The hepos plugins read and remove files there.
	sessionsDir = "sessions"
)

var (
	sessionID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{7,63}$`)
	// ompSession is a session's file or directory in omp and Pi,
	// <time>_<session>; a subagent's file lies in its session's directory.
	ompSession = regexp.MustCompile(`_([0-9a-f]{8}-[0-9a-f-]{27})(\.jsonl)?$`)
)

// agentSessions names the agent sessions hep runs in: Claude Code's, and
// omp's or Pi's. One harness can run inside another, and both are named.
// What a subagent submits belongs to the session a person talks to.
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

// toldAnswer is how often the session was told of an answer, and by the
// listener of which harness process last (0 for none).
type toldAnswer struct {
	Times   int `json:"times"`
	Process int `json:"process,omitempty"`
}

// toldAnswers are the answers a session was told of and hasn't read, by ID.
type toldAnswers map[string]toldAnswer

// due reports an answer the session wasn't told of yet, or only by a run of
// its harness that is over. An agent that chose not to read it isn't nagged.
func (t toldAnswers) due(id string, process int) bool {
	told := t[id]

	return told.Times < maxTold && (told.Times == 0 || process == 0 || told.Process != process)
}

// add records that the listener of process tells the session of the answer.
func (t *toldAnswers) add(id string, process int) {
	if *t == nil {
		*t = toldAnswers{}
	}

	(*t)[id] = toldAnswer{Times: (*t)[id].Times + 1, Process: process}
}

// sessionFile is where a product keeps its record of a session in an
// environment, as the JSON of a Log.
type sessionFile[Log any] struct{ path string }

// productStateDir is where hep keeps a product's local state.
func productStateDir(source config.Source, product string) (string, error) {
	dir, err := source.StateHome()

	return filepath.Join(dir, "hep", product), err
}

// openSession is the record of a session in a directory of the product's.
func openSession[Log any](
	source config.Source, product, records string, profile gateway.Profile, session string,
) (sessionFile[Log], error) {
	dir, err := productStateDir(source, product)

	return sessionFile[Log]{filepath.Join(dir, records, profile.StoreName()+"-"+session+".json")}, err
}

// read returns an empty log when the session has none.
func (f sessionFile[Log]) read() (*Log, error) {
	log := new(Log)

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
func (f sessionFile[Log]) update(change func(log *Log)) error {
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

// forgetOldFiles removes the files unused for keepSessions from the named
// directories of the product. One with the name of a file in sessionsDir, which
// is named first then, stays as long as that one.
func forgetOldFiles(source config.Source, product string, now time.Time, names ...string) {
	dir, err := productStateDir(source, product)
	if err != nil {
		return
	}

	for _, name := range names {
		entries, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil {
			continue
		}

		for _, entry := range entries {
			if name != sessionsDir {
				if _, err := os.Lstat(filepath.Join(dir, sessionsDir, entry.Name())); err == nil {
					continue
				}
			}

			if info, err := entry.Info(); err == nil && info.Mode().IsRegular() &&
				now.Sub(info.ModTime()) > keepSessions {
				//nolint:errcheck,gosec // A file that stays costs only its space; the next submission tries again.
				os.Remove(filepath.Join(dir, name, entry.Name()))
			}
		}
	}
}
