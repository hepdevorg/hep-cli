// Package history keeps a private, searchable copy of a person's own agent
// conversations on their computer: what they wrote and what their assistants
// answered, in one encrypted SQLite file, found by words and by meaning.
package history

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"
	_ "github.com/ncruces/go-sqlite3/vfs/adiantum" // the encrypting file layer named in the URI below.

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/redact"
)

// KeySize is the length of the database's encryption key.
const KeySize = 32

const (
	databaseName = "history.db"
	// busyWait is how long a command waits for another hep's write.
	busyWait = 10 * time.Second
	// schemaVersion is the layout below, in the database's user_version.
	schemaVersion = 1
)

// A turn is something one side said: a message, a pasted text in it, an answer
// to one question of a form, or an assistant's final answer. Its text is that of
// its passages, which overlap; a passage's id is the number people see. The
// words are an index over the passages' own text, so there is one copy of it.
const schema = `
CREATE TABLE setting(name TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE excluded(kind TEXT, value TEXT, PRIMARY KEY(kind, value)) WITHOUT ROWID;
CREATE TABLE session(
	id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, directory TEXT NOT NULL, path TEXT NOT NULL,
	size INTEGER NOT NULL, modified INTEGER NOT NULL, read INTEGER NOT NULL, tail BLOB NOT NULL);
CREATE TABLE place(session INTEGER, directory TEXT, PRIMARY KEY(session, directory)) WITHOUT ROWID;
CREATE TABLE turn(
	id INTEGER PRIMARY KEY, session INTEGER NOT NULL REFERENCES session, entry TEXT NOT NULL, part INTEGER NOT NULL,
	position INTEGER NOT NULL, time INTEGER NOT NULL, kind TEXT NOT NULL, UNIQUE(session, entry, part));
CREATE INDEX turn_position ON turn(session, position);
CREATE INDEX turn_entry ON turn(entry);
CREATE TABLE passage(
	id INTEGER PRIMARY KEY AUTOINCREMENT, turn INTEGER NOT NULL REFERENCES turn, start INTEGER NOT NULL,
	question TEXT NOT NULL, text TEXT NOT NULL);
CREATE INDEX passage_turn ON passage(turn);
CREATE TABLE vector(passage INTEGER PRIMARY KEY, value BLOB NOT NULL);
CREATE TABLE pending(passage INTEGER PRIMARY KEY);
CREATE VIRTUAL TABLE word USING fts5(
	question, text, content='passage', content_rowid='id', tokenize='porter unicode61 remove_diacritics 2');
INSERT INTO word(word, rank) VALUES('secure-delete', 1);
`

// ErrNotSetUp is a command before `hep history setup`.
var ErrNotSetUp = exit.New(exit.Blocked,
	"hep history is not set up; a person turns it on in a terminal with `hep history setup`")

// Store is the open database. One goroutine uses it.
type Store struct {
	// Disk tells which directories are the same.
	Disk Disk

	db  *sqlite3.Conn
	dir string
}

// Exists reports whether dir holds a database.
func Exists(dir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(dir, databaseName))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// Create makes an empty database in the private directory dir, encrypted with
// key. A nil key leaves it plain, for tests that look inside the file.
//
// What the person leaves out is written with the rest, in one transaction:
// there is never a history without it.
func Create(
	ctx context.Context, dir string, key []byte, settings map[string]string, left *Excluded,
) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	path := filepath.Join(dir, databaseName)

	//nolint:gosec // G304: hep's own file in its private directory.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}

	if err = file.Close(); err != nil {
		return nil, err
	}

	s, err := connect(ctx, dir, key)
	if err != nil {
		return nil, errors.Join(err, os.Remove(path))
	}

	err = s.write(func() error {
		if err := s.db.Exec(schema + fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
			return err
		}

		if err := s.Set(unfinished, "1"); err != nil {
			return err
		}

		for name, value := range settings {
			if err := s.Set(name, value); err != nil {
				return err
			}
		}

		return s.exclude(left)
	})
	if err != nil {
		return nil, errors.Join(err, s.Close(), os.Remove(path))
	}

	return s, nil
}

// Open opens the database in dir.
func Open(ctx context.Context, dir string, key []byte) (*Store, error) {
	if found, err := Exists(dir); err != nil || !found {
		return nil, errors.Join(err, ErrNotSetUp)
	}

	if err := private(dir); err != nil {
		return nil, err
	}

	s, err := connect(ctx, dir, key)
	if err != nil {
		return nil, err
	}

	version, err := s.number("PRAGMA user_version")
	if err == nil && version != schemaVersion {
		err = exit.New(exit.Blocked, "the history was written by another version of hep; update hep, or start again "+
			"with `hep history off` and `hep history setup`")
	}

	if err != nil {
		return nil, errors.Join(err, s.Close())
	}

	return s, nil
}

// private refuses a directory or database others can read, or a symlink.
func private(dir string) error {
	for path, kind := range map[string]fs.FileMode{dir: fs.ModeDir, filepath.Join(dir, databaseName): 0} {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}

		if info.Mode().Type() != kind || info.Mode().Perm()&0o077 != 0 {
			return exit.New(
				exit.Blocked,
				path+" must be private to you: a directory with mode 700 and a file with mode 600",
			)
		}
	}

	return nil
}

func connect(ctx context.Context, dir string, key []byte) (*Store, error) {
	// The key is a parameter of the name SQLite opens and never leaves this
	// process: no statement and no error holds it.
	name := url.URL{Scheme: "file", Path: filepath.Join(dir, databaseName)}
	if key != nil {
		name.RawQuery = "vfs=adiantum&hexkey=" + hex.EncodeToString(key)
	}

	db, err := sqlite3.OpenContext(ctx, name.String())
	if err != nil {
		return nil, unreadable(err)
	}

	s := &Store{Disk: OSDisk{}, db: db, dir: dir}

	err = db.BusyTimeout(busyWait)
	if err == nil {
		err = fts5.Register(db)
	}

	if err == nil {
		err = db.Exec(
			"PRAGMA journal_mode=WAL; PRAGMA secure_delete=ON; PRAGMA temp_store=memory; PRAGMA foreign_keys=ON",
		)
	}

	if err != nil {
		return nil, errors.Join(unreadable(err), db.Close())
	}

	return s, nil
}

// unreadable explains a file that is no database under this key.
func unreadable(err error) error {
	if errors.Is(err, sqlite3.NOTADB) || errors.Is(err, sqlite3.CORRUPT) {
		return exit.New(
			exit.Blocked,
			"the history can't be read: its file is damaged or its key is not the one it was "+
				"written with; start again with `hep history off` and `hep history setup`",
		)
	}

	return err
}

// Remove deletes the database and the model in dir.
func Remove(dir string) error {
	err := os.RemoveAll(filepath.Join(dir, modelDirectory))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if e := os.Remove(filepath.Join(dir, databaseName+suffix)); e != nil && !errors.Is(e, fs.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}

	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// write runs f in one transaction that holds the write lock from its start.
func (s *Store) write(f func() error) (err error) {
	tx, err := s.db.BeginImmediate()
	if err != nil {
		return unreadable(err)
	}

	defer tx.End(&err)

	return f()
}

// snapshot runs f, which only reads, on the history as it is now: what another
// hep forgets meanwhile stays whole until f ends.
func (s *Store) snapshot(f func() error) (err error) {
	tx := s.db.Begin()
	defer tx.End(&err)

	return f()
}

// run executes one statement; each row, when it is not nil, sees every row.
func (s *Store) run(sql string, each func(row *sqlite3.Stmt) error, args ...any) (err error) {
	stmt, _, err := s.db.Prepare(sql)
	if err != nil {
		return unreadable(err)
	}

	// Closing repeats the error of the last step.
	defer func() {
		if e := stmt.Close(); err == nil {
			err = unreadable(e)
		}
	}()

	for i, arg := range args {
		if err = bind(stmt, i+1, arg); err != nil {
			return err
		}
	}

	for stmt.Step() {
		if each == nil {
			continue
		}

		if err = each(stmt); err != nil {
			return err
		}
	}

	return unreadable(stmt.Err())
}

func bind(stmt *sqlite3.Stmt, i int, arg any) error {
	switch v := arg.(type) {
	case string:
		return stmt.BindText(i, v)
	case int64:
		return stmt.BindInt64(i, v)
	case int:
		return stmt.BindInt(i, v)
	case []byte:
		return stmt.BindBlob(i, v)
	default:
		return fmt.Errorf("history: no binding for %T", arg)
	}
}

func (s *Store) number(sql string, args ...any) (n int64, err error) {
	err = s.run(sql, func(row *sqlite3.Stmt) error {
		n = row.ColumnInt64(0)

		return nil
	}, args...)

	return n, err
}

// Setting is a stored setting, "" for none.
func (s *Store) Setting(name string) (value string, err error) {
	err = s.run("SELECT value FROM setting WHERE name=?", func(row *sqlite3.Stmt) error {
		value = row.ColumnText(0)

		return nil
	}, name)

	return value, err
}

// Set stores a setting.
func (s *Store) Set(name, value string) error {
	return s.run("INSERT INTO setting VALUES(?1,?2) ON CONFLICT DO UPDATE SET value=?2", nil, name, value)
}

// Known reports whether the history has the session.
func (s *Store) Known(session string) (bool, error) {
	n, err := s.number("SELECT count(*) FROM session WHERE name=?", session)

	return n > 0, err
}

// Project is a directory agents worked in and what the history has from there.
type Project struct {
	Directory string `json:"directory"`
	Sessions  int    `json:"sessions"`
	Messages  int    `json:"messages"`
}

// unfinished is the setting that stands from Create until the first time all
// conversations are in, with their vectors.
const unfinished = "unfinished"

// Finished reports whether the setup came to its end.
func (s *Store) Finished() (bool, error) {
	waiting, err := s.Setting(unfinished)

	return waiting == "", err
}

// Finish records that everything there was to take in is in.
func (s *Store) Finish() error {
	if done, err := s.Finished(); err != nil || done {
		return err
	}

	return s.run("DELETE FROM setting WHERE name=?", nil, unfinished)
}

// Pending counts the messages that have no vector yet, or only for some of
// their passages: words find them, meaning does not.
func (s *Store) Pending() (int, error) {
	n, err := s.number("SELECT count(DISTINCT p.turn) FROM pending JOIN passage p ON p.id=pending.passage")

	return int(n), err
}

// Totals counts what the history holds.
type Totals struct {
	Sessions  int       `json:"sessions"`
	Person    int       `json:"person_messages"`
	Assistant int       `json:"assistant_messages"`
	Passages  int       `json:"passages"`
	Pending   int       `json:"without_vectors"`
	Purging   bool      `json:"deletion_pending"`
	Projects  []Project `json:"projects"`
}

// Totals counts sessions, messages and passages.
func (s *Store) Totals() (*Totals, error) {
	t := &Totals{Projects: []Project{}}

	err := s.run(`SELECT (SELECT count(*) FROM session), count(*) FILTER (WHERE kind<>'reply'),
		count(*) FILTER (WHERE kind='reply'), (SELECT count(*) FROM passage),
		(SELECT count(*) FROM setting WHERE name='`+purging+`') FROM turn`, func(row *sqlite3.Stmt) error {
		t.Sessions, t.Person, t.Assistant = row.ColumnInt(0), row.ColumnInt(1), row.ColumnInt(2)
		t.Passages, t.Purging = row.ColumnInt(3), row.ColumnInt(4) > 0

		return nil
	})
	if err != nil {
		return nil, err
	}

	if t.Pending, err = s.Pending(); err != nil {
		return nil, err
	}

	return t, s.run(`SELECT directory, count(DISTINCT session.id), count(turn.id) FROM session
		LEFT JOIN turn ON turn.session=session.id GROUP BY directory ORDER BY 3 DESC, 1`, func(row *sqlite3.Stmt) error {
		t.Projects = append(
			t.Projects,
			Project{redact.Credentials(row.ColumnText(0)), row.ColumnInt(1), row.ColumnInt(2)},
		)

		return nil
	})
}
