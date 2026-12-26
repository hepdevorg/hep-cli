package history

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// ErrDeletionPending is a deletion whose old copies are still in the
// database's log because another process is reading it.
var ErrDeletionPending = exit.New(exit.Blocked, "the deletion is not finished: another hep is using the history, "+
	"so deleted text is still in its encrypted log file; run `hep history status` once that command ends")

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
	if err != nil || count == 0 {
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

	return turns, s.run("DELETE FROM session WHERE id=?", nil, id)
}

// Purge ends a deletion. SQLite overwrote the deleted pages, but the write-ahead
// log still has what was in them: it is copied into the database and cut to
// nothing. Another process reading the history blocks that, which is
// ErrDeletionPending.
func (s *Store) Purge() error {
	waiting, err := s.Setting(purging)
	if err != nil || waiting == "" {
		return err
	}

	// A search must not wait long for this; whoever comes next tries again.
	if err = s.db.BusyTimeout(purgeWait); err != nil {
		return err
	}

	_, _, err = s.db.WALCheckpoint("main", sqlite3.CHECKPOINT_TRUNCATE)

	if e := s.db.BusyTimeout(busyWait); e != nil {
		return errors.Join(err, e)
	}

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

// Excluded are the directories and sessions the person left out.
type Excluded struct {
	Projects []string `json:"projects"`
	Sessions []string `json:"sessions"`
}

// covers reports whether session, which works in directories, is left out.
func (e *Excluded) covers(session string, directories []string) bool {
	for _, name := range e.Sessions {
		if name == session {
			return true
		}
	}

	for _, project := range e.Projects {
		for _, directory := range directories {
			if within(directory, project) {
				return true
			}
		}
	}

	return false
}

func within(directory, project string) bool {
	return directory == project || strings.HasPrefix(directory, strings.TrimSuffix(project, "/")+"/")
}

// Excluded lists what the person left out.
func (s *Store) Excluded() (*Excluded, error) {
	e := &Excluded{Projects: []string{}, Sessions: []string{}}
	err := s.run("SELECT kind, value FROM excluded ORDER BY kind, value", func(row *sqlite3.Stmt) error {
		if row.ColumnText(0) == "project" {
			e.Projects = append(e.Projects, row.ColumnText(1))
		} else {
			e.Sessions = append(e.Sessions, row.ColumnText(1))
		}

		return nil
	})

	return e, err
}

// Forgotten is what Forget deleted.
type Forgotten struct {
	Sessions int `json:"sessions"`
	Messages int `json:"messages"`
	// Copies are other sessions that hold some of the same messages: going back
	// in a conversation, or forking it, copies its beginning.
	Copies []string `json:"copies"`
}

// Forget deletes the named session, or every session that works in the
// directory project or below it, and leaves it out from now on.
func (s *Store) Forget(session, project string) (*Forgotten, error) {
	done := &Forgotten{Copies: []string{}}

	err := s.write(func() error {
		kind, value := "session", session
		if project != "" {
			kind, value = "project", project
		}

		if err := s.run("INSERT OR IGNORE INTO excluded VALUES(?,?)", nil, kind, value); err != nil {
			return err
		}

		var ids []int64

		err := s.run("SELECT id, name, directory FROM session", func(row *sqlite3.Stmt) error {
			if row.ColumnText(1) == session || project != "" && within(row.ColumnText(2), project) {
				ids = append(ids, row.ColumnInt64(0))
			}

			return nil
		})
		if err != nil {
			return err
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
		return s.run("SELECT name FROM session ORDER BY name", func(row *sqlite3.Stmt) error {
			if copies[row.ColumnText(0)] {
				done.Copies = append(done.Copies, row.ColumnText(0))
			}

			return nil
		})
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
