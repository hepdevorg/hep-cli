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
	"strings"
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
	// newDatabaseName is one that Create has not finished.
	newDatabaseName = "new.db"
	// Patience is how long a command that changes the history waits for another
	// process's lock.
	Patience = 5 * time.Second
	// AnswerPatience is that of a command that only wants an answer.
	AnswerPatience = 2 * time.Second
	// schemaVersion is the layout below, in the database's user_version.
	schemaVersion = 2
)

// A turn is something one side said: a message, a pasted text in it, an answer
// to one question of a form, or an assistant's final answer. Its text is that of
// its passages, which overlap; a passage's id is the number people see. The
// words are an index over the passages' own text, so there is one copy of it.
//
// source is the profile a session belongs to. An excluded row of the kind alias
// is another name of the project "of", and counts while that one is left out.
const schema = `
CREATE TABLE excluded(kind TEXT, value TEXT, of TEXT NOT NULL DEFAULT '', PRIMARY KEY(kind, value, of)) WITHOUT ROWID;
CREATE TABLE session(
	id INTEGER PRIMARY KEY, source TEXT NOT NULL, name TEXT NOT NULL, directory TEXT NOT NULL, path TEXT NOT NULL,
	size INTEGER NOT NULL, modified INTEGER NOT NULL, read INTEGER NOT NULL, tail BLOB NOT NULL, UNIQUE(source, name));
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

const settings = "CREATE TABLE setting(name TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;"

// ErrNone is a history that does not exist: nothing was read yet.
var ErrNone = exit.New(exit.NotFound, "hep history has read nothing yet; `hep history search` starts it")

// Store is the open database. One goroutine uses it.
type Store struct {
	// patience is how long it waits for one lock, waiting since when, and tired
	// whether that was in vain.
	patience time.Duration
	waiting  time.Time
	tired    bool

	// Disk tells which directories are the same.
	Disk Disk
	// Check, if there is one, is called between the steps of a reading, and may end
	// its context.
	Check func()
	// Left are projects the person's configuration leaves out, each by all its
	// Names.
	Left [][]string
	// Visible are the profiles whose conversations may be shown; nil is all.
	Visible []string

	db  *sqlite3.Conn
	dir string
	// seen is the visible passages of a search, a bit each.
	seen []uint64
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
func Create(ctx context.Context, dir string, key []byte, left *Excluded) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	// It gets its name once it is whole: others open what has that name.
	path := filepath.Join(dir, newDatabaseName)
	if err := removeDatabase(path); err != nil {
		return nil, err
	}

	//nolint:gosec // G304: hep's own file in its private directory.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}

	if err = file.Close(); err != nil {
		return nil, err
	}

	s, err := connect(ctx, dir, newDatabaseName, key, Patience)
	if err != nil {
		return nil, errors.Join(err, os.Remove(path))
	}

	err = s.write(func() error {
		if err := s.db.Exec(settings + schema + fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
			return err
		}

		if err := s.Set(unfinished, "1"); err != nil {
			return err
		}

		return s.exclude(left)
	})
	if err = errors.Join(err, s.Close()); err != nil {
		return nil, errors.Join(err, removeDatabase(path))
	}

	if err = os.Rename(path, filepath.Join(dir, databaseName)); err != nil {
		return nil, err
	}

	return Open(ctx, dir, key, Patience)
}

// Open opens the database in dir.
func Open(ctx context.Context, dir string, key []byte, patience time.Duration) (*Store, error) {
	if found, err := Exists(dir); err != nil || !found {
		return nil, errors.Join(err, ErrNone)
	}

	if err := private(dir); err != nil {
		return nil, err
	}

	s, err := connect(ctx, dir, databaseName, key, patience)
	if err != nil {
		return nil, err
	}

	version, err := s.number("PRAGMA user_version")
	if err == nil && version == 1 {
		version, err = schemaVersion, s.rebuild()
	}

	if err == nil && version != schemaVersion {
		err = exit.New(exit.Blocked, "the history was written by another version of hep; update hep, or start again "+
			"with `hep history off` and `hep history on`")
	}

	if err != nil {
		return nil, errors.Join(err, s.Close())
	}

	return s, nil
}

// Before is what only the history itself knows when a later hep finds one.
type Before struct {
	// Profile is the one omp profile that a history of version 1 was set up to
	// read, and Sessions the directory of its sessions; "" for a later one.
	Profile, Sessions string
	Projects          []string
	LeftSessions      []string
}

// Look reads that, and changes nothing.
func Look(ctx context.Context, dir string, key []byte, patience time.Duration) (before *Before, err error) {
	if err = private(dir); err != nil {
		return nil, err
	}

	s, err := connect(ctx, dir, databaseName, key, patience)
	if err != nil {
		return nil, err
	}

	defer func() { err = errors.Join(err, s.Close()) }()

	before = &Before{}
	if before.Profile, err = s.Setting("profile"); err != nil {
		return nil, unreadable(err)
	}

	if before.Sessions, err = s.Setting("sessions"); err != nil {
		return nil, err
	}

	version, err := s.number("PRAGMA user_version")
	if err != nil {
		return nil, err
	}

	if version > 1 {
		left, err := s.Recorded()
		if err != nil {
			return nil, err
		}

		before.Projects, before.LeftSessions = left.Projects, left.Sessions

		return before, nil
	}

	return before, s.run("SELECT kind, value FROM excluded", func(row *sqlite3.Stmt) error {
		if row.ColumnText(0) == "project" {
			before.Projects = append(before.Projects, row.ColumnText(1))
		} else {
			before.LeftSessions = append(before.LeftSessions, row.ColumnText(1))
		}

		return nil
	})
}

// rebuild empties a history of version 1, which knew one profile only: what is
// left out stays left out, passages get new numbers, and everything else is read
// again. Which profile that was stays for Chosen.
func (s *Store) rebuild() error {
	return s.write(func() error {
		// Another hep can have done it meanwhile.
		if version, err := s.number("PRAGMA user_version"); err != nil || version != 1 {
			return err
		}

		left := &Excluded{}

		err := s.run("SELECT kind, value FROM excluded", func(row *sqlite3.Stmt) error {
			if row.ColumnText(0) == "project" {
				left.Projects = append(left.Projects, row.ColumnText(1))
			} else {
				left.Sessions = append(left.Sessions, row.ColumnText(1))
			}

			return nil
		})
		if err != nil {
			return err
		}

		last, err := s.number("SELECT coalesce(max(seq),0) FROM sqlite_sequence WHERE name='passage'")
		if err != nil {
			return err
		}

		if err = s.db.Exec(
			"DROP TABLE word; DROP TABLE pending; DROP TABLE vector; DROP TABLE passage; DROP TABLE turn; " +
				"DROP TABLE place; DROP TABLE session; DROP TABLE excluded; " + schema +
				fmt.Sprintf("PRAGMA user_version=%d; ", schemaVersion),
		); err != nil {
			return unreadable(err)
		}

		// A number someone noted down must not name another passage now.
		if err = s.run("INSERT INTO sqlite_sequence(name, seq) VALUES('passage',?)", nil, last); err != nil {
			return err
		}

		return errors.Join(s.Set(unfinished, "1"), s.Set(purging, "1"), s.exclude(left))
	})
}

// among is a condition that the column is a visible profile, and its values.
func (s *Store) among(column string) (condition string, values []any) {
	if s.Visible == nil {
		return "1", nil
	}

	for _, id := range s.Visible {
		values = append(values, id)
	}

	return column + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")", values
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

func connect(
	ctx context.Context, dir, file string, key []byte, patience time.Duration,
) (*Store, error) {
	// The key is a parameter of the name SQLite opens and never leaves this
	// process: no statement and no error holds it.
	// mode=rw: one that was deleted meanwhile is not made again.
	name := url.URL{Scheme: "file", Path: filepath.Join(dir, file), RawQuery: "mode=rw"}
	if key != nil {
		name.RawQuery += "&vfs=adiantum&hexkey=" + hex.EncodeToString(key)
	}

	db, err := sqlite3.OpenContext(ctx, name.String())
	if err != nil {
		return nil, unreadable(err)
	}

	s := &Store{Disk: OSDisk{}, db: db, dir: dir}

	s.patience = patience

	err = db.BusyHandler(s.waits)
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
				"written with; start again with `hep history off` and `hep history on`",
		)
	}

	return err
}

// Remove deletes the database and the model in dir.
func Remove(dir string) error {
	return errors.Join(os.RemoveAll(filepath.Join(dir, modelDirectory)),
		removeDatabase(filepath.Join(dir, databaseName)), removeDatabase(filepath.Join(dir, newDatabaseName)))
}

func removeDatabase(path string) (err error) {
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if e := os.Remove(path + suffix); e != nil && !errors.Is(e, fs.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}

	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// waits is asked again and again while another process holds a lock. Once it has
// lost its patience it waits for no lock any more: whoever holds one for that long
// may be suspended, and can hold all of them.
func (s *Store) waits(ctx context.Context, count int) bool {
	if s.tired {
		return false
	}

	if count == 0 {
		s.waiting = time.Now()
	} else if time.Since(s.waiting) >= s.patience {
		s.tired = true

		return false
	}

	select {
	case <-time.After(2 * time.Millisecond):
		return true
	case <-ctx.Done():
		return false
	}
}

// Busy reports whether err is another process holding a lock of the database for
// too long, as one that was suspended does.
// SQLite calls it a protocol error when that one stopped while it set up what the
// connections share; that takes 10 seconds, whatever the patience.
func Busy(err error) bool { return errors.Is(err, sqlite3.BUSY) || errors.Is(err, sqlite3.PROTOCOL) }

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

// Pending counts the visible messages that have no vector yet, or only for some
// of their passages: words find them, meaning does not.
func (s *Store) Pending() (int, error) {
	condition, values := s.among("s.source")
	n, err := s.number("SELECT count(DISTINCT p.turn) FROM pending JOIN passage p ON p.id=pending.passage "+
		"JOIN turn t ON t.id=p.turn JOIN session s ON s.id=t.session WHERE "+condition, values...)

	return int(n), err
}

// Waiting reports whether any passage has no vector yet.
func (s *Store) Waiting() (bool, error) {
	n, err := s.number("SELECT EXISTS (SELECT 1 FROM pending)")

	return n > 0, err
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
	Profiles  []Profile `json:"profiles"`
}

// Profile is a harness's profile and how many of its sessions are in.
type Profile struct {
	ID       string `json:"id"`
	Sessions int    `json:"sessions"`
}

// Totals counts the visible sessions, messages and passages.
func (s *Store) Totals() (*Totals, error) {
	t := &Totals{Projects: []Project{}, Profiles: []Profile{}}
	condition, values := s.among("s.source")

	for _, count := range []struct {
		what string
		into *int
	}{
		{"count(DISTINCT p.turn) FILTER (WHERE t.kind<>'reply')", &t.Person},
		{"count(DISTINCT p.turn) FILTER (WHERE t.kind='reply')", &t.Assistant},
		{"count(*)", &t.Passages},
	} {
		n, err := s.number("SELECT "+count.what+
			" FROM passage p JOIN turn t ON t.id=p.turn JOIN session s ON s.id=t.session WHERE "+condition, values...)
		if err != nil {
			return nil, err
		}

		*count.into = int(n)
	}

	waiting, err := s.Setting(purging)
	if err != nil {
		return nil, err
	}

	t.Purging = waiting != ""

	if t.Pending, err = s.Pending(); err != nil {
		return nil, err
	}

	err = s.run("SELECT s.source, count(*) FROM session s WHERE "+condition+" GROUP BY 1 ORDER BY 1",
		func(row *sqlite3.Stmt) error {
			t.Profiles = append(t.Profiles, Profile{row.ColumnText(0), row.ColumnInt(1)})
			t.Sessions += row.ColumnInt(1)

			return nil
		}, values...)
	if err != nil {
		return nil, err
	}

	err = s.run(`SELECT s.directory, count(DISTINCT s.id), count(t.id) FROM session s LEFT JOIN turn t ON t.session=s.id
		WHERE `+condition+` GROUP BY s.directory ORDER BY 3 DESC, 1`, func(row *sqlite3.Stmt) error {
		t.Projects = append(
			t.Projects,
			Project{redact.Credentials(row.ColumnText(0)), row.ColumnInt(1), row.ColumnInt(2)},
		)

		return nil
	}, values...)

	return t, err
}
