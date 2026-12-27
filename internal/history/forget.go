package history

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// ErrDeletionPending is a deletion whose old copies are still in the
// database's log because another process is reading it.
var ErrDeletionPending = exit.New(exit.Blocked, "the deletion is not finished: another hep is using the history, "+
	"so deleted text is still in its encrypted log file; the next `hep history search` finishes it")

// purgeWait is how long a deletion waits for readers of the history to end.
const purgeWait = time.Second

// purging is the setting that stands from a deletion to the moment its last
// copy is gone.
const purging = "purging"

// deleteTurns deletes the turns the condition picks: their words, vectors,
// passages and themselves. It runs in a write transaction.
func (s *Store) deleteTurns(where string, args ...any) (int, error) {
	turns := "(SELECT id FROM turn WHERE " + where + ")"
	passages := "(SELECT id FROM passage WHERE turn IN " + turns + ")"

	count, err := s.number("SELECT count(*) FROM turn WHERE "+where, args...)
	if err != nil {
		return 0, err
	}

	for _, sql := range []string{
		// The index finds what to delete by the text it indexed.
		"INSERT INTO word(word, rowid, question, text) SELECT 'delete', id, question, text FROM passage WHERE turn IN " + turns,
		"DELETE FROM vector WHERE passage IN " + passages,
		"DELETE FROM pending WHERE passage IN " + passages,
		"DELETE FROM passage WHERE turn IN " + turns,
		"DELETE FROM turn WHERE " + where,
	} {
		if err := s.run(sql, nil, args...); err != nil {
			return 0, err
		}
	}

	return int(count), s.Set(purging, "1")
}

// forgetSession deletes a session with everything it said.
func (s *Store) forgetSession(id int64) (int, error) {
	turns, err := s.deleteTurns("session=?", id)
	if err != nil {
		return 0, err
	}

	// Its name and directories go too, also when it said nothing.
	if err = s.run("DELETE FROM place WHERE session=?", nil, id); err != nil {
		return 0, err
	}

	return turns, s.run("DELETE FROM session WHERE id=?", nil, id)
}

// Purging reports whether deleted text is still in the database's log.
func (s *Store) Purging() (bool, error) {
	waiting, err := s.Setting(purging)

	return waiting != "", err
}

// Purge ends a deletion. SQLite overwrote the deleted pages, but the write-ahead
// log still has what was in them: it is copied into the database and cut to
// nothing. Another process reading the history blocks that, which is
// ErrDeletionPending.
func (s *Store) Purge() error {
	waiting, err := s.Purging()
	if err != nil || !waiting {
		return err
	}

	// A search must not wait long for this; whoever comes next tries again.
	patience, tired := s.patience, s.tired
	s.patience = min(patience, purgeWait)

	_, _, err = s.db.WALCheckpoint("main", sqlite3.CHECKPOINT_TRUNCATE)

	// A reader in the way is no reason to wait for nothing else.
	s.patience, s.tired = patience, tired

	if errors.Is(err, sqlite3.BUSY) || errors.Is(err, sqlite3.LOCKED) {
		return ErrDeletionPending
	}

	if err != nil {
		return err
	}

	if info, err := os.Stat(filepath.Join(s.dir, databaseName+"-wal")); err == nil && info.Size() > 0 {
		return ErrDeletionPending // written to again since
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return s.run("DELETE FROM setting WHERE name=?", nil, purging)
}

// Recorded is Excluded without the configuration: what was left out for good, by
// every name that sessions were seen to use.
func (s *Store) Recorded() (*Excluded, error) {
	left := s.Left
	s.Left = nil

	defer func() { s.Left = left }()

	return s.Excluded()
}

// Excluded lists what the person left out, here and in their configuration.
func (s *Store) Excluded() (*Excluded, error) {
	e := &Excluded{Projects: []string{}, Sessions: []string{}, Disk: s.Disk}
	aliases := map[string][]string{}

	err := s.run("SELECT kind, value, of FROM excluded ORDER BY kind DESC, value", func(row *sqlite3.Stmt) error {
		switch value := row.ColumnText(1); row.ColumnText(0) {
		case "project":
			e.Projects = append(e.Projects, value)
		case "session":
			e.Sessions = append(e.Sessions, value)
		default:
			aliases[row.ColumnText(2)] = append(aliases[row.ColumnText(2)], value)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	for _, names := range s.Left {
		e.Projects = append(e.Projects, names...)
	}

	// An alias can have been found through another one.
	for i := 0; i < len(e.Projects); i++ {
		e.Projects = append(e.Projects, aliases[e.Projects[i]]...)
		delete(aliases, e.Projects[i])
	}

	slices.Sort(e.Projects)
	e.Projects = slices.Compact(e.Projects)

	return e, nil
}

// exclude records what the person leaves out from now on.
func (s *Store) exclude(left *Excluded) error {
	for kind, values := range map[string][]string{"project": left.Projects, "session": left.Sessions} {
		for _, value := range values {
			if err := s.run("INSERT OR IGNORE INTO excluded(kind, value) VALUES(?,?)", nil, kind, value); err != nil {
				return err
			}
		}
	}

	return nil
}

// Forgotten is what Forget deleted.
type Forgotten struct {
	Sessions int `json:"sessions"`
	Messages int `json:"messages"`
	// Unread counts sessions of omp's that the history had not read yet and
	// now never will.
	Unread int `json:"unread_sessions"`
	// Copies are other sessions that hold some of the same messages: going back
	// in a conversation, or forking it, copies its beginning.
	Copies []string `json:"copies"`
}

// Matching lists the stored sessions left covers, by any directory they work
// or worked in, and counts those of omp's sessions there that are neither stored
// nor left out yet.
func (s *Store) Matching(left *Excluded, there []Session) (stored []int64, unread int, err error) {
	before, err := s.Excluded()
	if err != nil {
		return nil, 0, err
	}

	names := map[string]bool{}

	sessions, err := s.sessions()
	if err != nil {
		return nil, 0, err
	}

	for i := range sessions {
		directories, err := s.places(sessions[i].id)
		if err != nil {
			return nil, 0, err
		}

		names[sessions[i].key()] = true

		// Where its directories led is stored with it, so an unclear one today
		// changes nothing.
		out, err := left.LeavesOutSession(Session{ID: sessions[i].name, Directories: directories})
		if err != nil && !errors.Is(err, ErrUnclear) {
			return nil, 0, err
		}

		if out {
			stored = append(stored, sessions[i].id)
		}
	}

	for _, session := range there {
		if names[session.key()] {
			continue
		}

		// What is unclear is not counted: the next search says so.
		out, err := left.LeavesOutSession(session)
		if err != nil || !out {
			continue
		}

		if already, err := before.LeavesOutSession(session); err != nil || !already {
			unread++
		}
	}

	return stored, unread, nil
}

// Hidden reports whether the session is stored for a profile that is not visible,
// and for none that is.
func (s *Store) Hidden(session string) (bool, error) {
	condition, values := s.among("source")

	n, err := s.number("SELECT count(*) > 0 AND count(*) FILTER (WHERE "+condition+")=0 FROM session WHERE name=?",
		append(values, session)...)

	return n > 0, err
}

// places are the directories a session works in, or did when it was read.
func (s *Store) places(session int64) (directories []string, err error) {
	err = s.run("SELECT directory FROM place WHERE session=?", func(row *sqlite3.Stmt) error {
		directories = append(directories, row.ColumnText(0))

		return nil
	}, session)

	return directories, err
}

// Forget deletes what left covers and leaves it out from now on, also when there
// is nothing of it yet. there are omp's own sessions.
func (s *Store) Forget(left *Excluded, there []Session) (*Forgotten, error) {
	done := &Forgotten{Copies: []string{}}

	err := s.write(func() error {
		ids, unread, err := s.Matching(left, there)
		if err != nil {
			return err
		}

		done.Unread = unread

		if err = s.exclude(left); err != nil {
			return err
		}

		// The names omp's sessions have for the project count too.
		for _, session := range there {
			if _, err = s.leavesOut(left, session); err != nil && !errors.Is(err, ErrUnclear) {
				return err
			}
		}

		copies := map[string]bool{}

		for _, id := range ids {
			if err := s.copiesOf(id, copies); err != nil {
				return err
			}
		}

		for _, id := range ids {
			messages, err := s.forgetSession(id)
			if err != nil {
				return err
			}

			done.Sessions++
			done.Messages += messages
		}

		// A copy forgotten with the rest is no copy any more.
		condition, visible := s.among("source")

		return s.run(
			"SELECT DISTINCT name FROM session WHERE "+condition+" ORDER BY name",
			func(row *sqlite3.Stmt) error {
				if copies[row.ColumnText(0)] {
					done.Copies = append(done.Copies, row.ColumnText(0))
				}

				return nil
			},
			visible...)
	})

	return done, err
}

func (s *Store) copiesOf(id int64, into map[string]bool) error {
	return s.run(
		`SELECT DISTINCT o.name FROM turn t JOIN turn c ON c.entry=t.entry AND c.time=t.time AND c.session<>t.session
		JOIN session o ON o.id=c.session WHERE t.session=?`,
		func(row *sqlite3.Stmt) error {
			into[row.ColumnText(0)] = true

			return nil
		},
		id,
	)
}
