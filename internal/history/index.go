package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ncruces/go-sqlite3"

	"github.com/hepdevorg/hep-cli/internal/redact"
)

// Progress is what a refresh did.
type Progress struct {
	// Added and Forgotten count messages.
	Added     int `json:"added"`
	Forgotten int `json:"forgotten"`
	// Damaged counts transcript lines that could not be read.
	Damaged int `json:"damaged_lines"`
	// Unread counts sessions with new messages the refresh had no time for.
	Unread int `json:"unread_sessions"`
	// Unclear counts sessions that are not read because their file can't be, or
	// because nobody can tell whether a directory of theirs is in a project that is
	// left out.
	Unclear int `json:"unclear_sessions"`
	// Missing is whether omp's sessions could not be read, so that nothing was
	// added or forgotten.
	Missing bool `json:"sessions_missing"`
	// Pending counts messages that only words find, until they have a vector.
	Pending int `json:"without_vectors"`
}

// Source is a profile of a harness and where its conversations are.
type Source struct {
	// ID is <harness>/<profile>.
	ID string
	// Sessions is its sessions directory.
	Sessions string
}

// Sources are the profiles that are read.
type Sources struct {
	List []Source
	// Sure is whether a profile that is not in List is left out or deleted, and
	// not only out of reach: what it said is then forgotten.
	Sure bool
}

func (f Sources) find(id string) *Source {
	for i := range f.List {
		if f.List[i].ID == id {
			return &f.List[i]
		}
	}

	return nil
}

// known is a session the history has.
type known struct {
	id             int64
	source, name   string
	path           string
	size, modified int64
	read           int64
	tail           []byte
}

func (k *known) key() string { return k.source + "\x00" + k.name }

// Read brings the words of the history up to date with the transcripts: it
// forgets the sessions whose file is gone and adds what is new, which words
// find at once. Vectors come after it (Embed). It reads at least one changed
// session, and stops before the next once until is past; the zero time is no
// limit.
func (s *Store) Read(
	ctx context.Context, from Sources, until time.Time, report func(done, all int),
) (*Progress, error) {
	sessions, err := s.sessions()
	if err != nil {
		return nil, err
	}

	excluded, err := s.Excluded()
	if err != nil {
		return nil, err
	}

	byPath := make(map[string]*known, len(sessions))
	for i := range sessions {
		byPath[sessions[i].path] = &sessions[i]
	}

	var (
		done    = &Progress{}
		present = make(map[string]bool, len(sessions))
		away    = map[string]bool{}
		unread  []string // the names of files that could not be read
		changed []transcript
	)

	for _, source := range from.List {
		files, err := transcripts(source)
		if errors.Is(err, ErrSessions) {
			away[source.ID] = true

			continue
		}

		if err != nil {
			return nil, err
		}

		for _, file := range files {
			if k := byPath[file.path]; k != nil && k.source == file.source {
				present[k.key()] = true

				if k.size != file.size || k.modified != file.modified {
					changed = append(changed, file)
				}

				continue
			}

			h, err := readHeader(file.path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				unread = append(unread, filepath.Base(file.path))
				done.Unclear++
			}

			if h == nil {
				continue
			}

			// One that can't be told is told when it is read.
			out, err := s.leavesOut(excluded, h.session(file.source))
			if err != nil && !errors.Is(err, ErrUnclear) {
				return nil, err
			}

			if !out {
				present[h.session(file.source).key()] = true // new, or moved here

				changed = append(changed, file)
			}
		}
	}

	done.Missing = len(from.List) > 0 && len(away) == len(from.List)

	for i := range sessions {
		k := &sessions[i]

		stays, err := s.stays(k, excluded, from)
		if err != nil {
			return nil, err
		}

		if source := from.find(k.source); stays && source != nil {
			done.Missing = done.Missing || away[k.source]
			// omp has a session's ID in the name of its file.
			stays = away[k.source] || present[k.key()] || archived(source.Sessions, k.path) ||
				slices.ContainsFunc(unread, func(name string) bool { return strings.Contains(name, k.name) })
		}

		if stays {
			continue
		}

		if err = s.forgetKnown(k, done); err != nil {
			return nil, err
		}
	}

	// The newest conversations first, should time run out.
	slices.SortFunc(changed, func(a, b transcript) int { return int(min(1, max(-1, b.modified-a.modified))) })

	for i, file := range changed {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if i > 0 && !until.IsZero() && time.Now().After(until) {
			done.Unread += len(changed) - i

			break
		}

		if report != nil {
			report(i, len(changed))
		}

		if err := s.readSteps(ctx, file, until, done); err != nil {
			return nil, err
		}
	}

	return done, nil
}

// readStep is how long one transaction reads: another hep that has something to
// write or to delete waits no longer than this.
const readStep = 200 * time.Millisecond

// readSteps reads one transcript to its end, or until until.
func (s *Store) readSteps(ctx context.Context, file transcript, until time.Time, done *Progress) error {
	for {
		pause := time.Now().Add(readStep)

		last := !until.IsZero() && until.Before(pause)
		if last {
			pause = until
		}

		before := done.Unread

		if err := s.readTranscript(ctx, file, pause, done); err != nil {
			return err
		}

		if s.Check != nil {
			s.Check()
		}

		if done.Unread == before || last {
			return nil
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		done.Unread = before
	}
}

// stays reports whether what is stored of a session may stay: it is not left
// out, by whatever name, and neither is its profile. Where its directories led is
// stored with them.
func (s *Store) stays(k *known, excluded *Excluded, from Sources) (bool, error) {
	if from.Sure && from.find(k.source) == nil {
		return false, nil
	}

	directories, err := s.places(k.id)
	if err != nil {
		return false, err
	}

	out, err := s.leavesOut(excluded, Session{ID: k.name, Directories: directories})
	if err != nil && !errors.Is(err, ErrUnclear) {
		return false, err
	}

	return !out, nil
}

func (s *Store) forgetKnown(k *known, done *Progress) error {
	return s.write(func() error {
		messages, err := s.forgetSession(k.id)
		done.Forgotten += messages

		return err
	})
}

// Due reports whether Enforce would forget something. It writes nothing.
func (s *Store) Due(from Sources) (bool, error) {
	sessions, err := s.sessions()
	if err != nil {
		return false, err
	}

	excluded, err := s.Excluded()
	if err != nil {
		return false, err
	}

	for i := range sessions {
		k := &sessions[i]
		if from.Sure && from.find(k.source) == nil {
			return true, nil
		}

		directories, err := s.places(k.id)
		if err != nil {
			return false, err
		}

		out, err := excluded.LeavesOutSession(Session{ID: k.name, Directories: directories})
		if err != nil && !errors.Is(err, ErrUnclear) || out {
			return out, err
		}
	}

	return false, nil
}

// Enforce forgets what is left out by now, without reading anything new. It
// reports how many messages that were.
func (s *Store) Enforce(from Sources) (int, error) {
	sessions, err := s.sessions()
	if err != nil {
		return 0, err
	}

	excluded, err := s.Excluded()
	if err != nil {
		return 0, err
	}

	done := &Progress{}

	for i := range sessions {
		stays, err := s.stays(&sessions[i], excluded, from)
		if err == nil && !stays {
			err = s.forgetKnown(&sessions[i], done)
		}

		if err != nil {
			return done.Forgotten, err
		}
	}

	return done.Forgotten, nil
}

func (s *Store) sessions() ([]known, error) {
	var found []known

	err := s.run(
		"SELECT id, source, name, path, size, modified, read, tail FROM session",
		func(row *sqlite3.Stmt) error {
			found = append(found, scanKnown(row))

			return nil
		},
	)

	return found, err
}

func scanKnown(row *sqlite3.Stmt) known {
	return known{
		id: row.ColumnInt64(0), source: row.ColumnText(1), name: row.ColumnText(2), path: row.ColumnText(3),
		size: row.ColumnInt64(4), modified: row.ColumnInt64(5), read: row.ColumnInt64(6), tail: row.ColumnBlob(7, nil),
	}
}

// pathless is err without the name of the file: the caller may be another
// profile's.
func pathless(err error) error {
	if at, ok := errors.AsType[*fs.PathError](err); ok {
		return fmt.Errorf("a conversation can't be read: %w", at.Err)
	}

	return err
}

// readTranscript adds what is new in one transcript in one transaction: a
// failure leaves the session as it was. Past until it stops at the end of
// a message, and the next refresh goes on from there.
func (s *Store) readTranscript(
	ctx context.Context, file transcript, until time.Time, done *Progress,
) (err error) {
	h, err := readHeader(file.path)
	if errors.Is(err, os.ErrNotExist) || h == nil && err == nil {
		return nil // gone or being rewritten; the next refresh sees what became of it
	}

	if err != nil {
		done.Unclear++ // what is stored of it stays

		return nil
	}

	input, err := os.Open(file.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		done.Unclear++ // as above

		return nil
	}

	defer func() { err = pathless(errors.Join(err, input.Close())) }()

	step := Progress{}

	err = s.write(func() error {
		// Read under the write lock: another hep may have been here, or the
		// person may have left the session out since.
		excluded, err := s.Excluded()
		if err != nil {
			return err
		}

		// A session can come into a project that is left out, by a directory
		// added to it: then what it said before goes too.
		out, err := s.leavesOut(excluded, h.session(file.source))
		if errors.Is(err, ErrUnclear) {
			step.Unclear++

			return nil
		}

		if err != nil {
			return err
		}

		if out {
			step.Forgotten, err = s.forgetNamed(file.source, h.ID)

			return err
		}

		k, err := s.sessionFor(h, file, &step)
		if err != nil {
			return err
		}

		return s.follow(ctx, k, file, input, until, &step)
	})
	if err == nil {
		done.Added += step.Added
		done.Forgotten += step.Forgotten
		done.Damaged += step.Damaged
		done.Unread += step.Unread
		done.Unclear += step.Unclear
	}

	return err
}

// forgetNamed forgets the session with that name, if it is stored.
func (s *Store) forgetNamed(source, name string) (messages int, err error) {
	id, err := s.number("SELECT id FROM session WHERE source=? AND name=?", source, name)
	if err != nil || id == 0 {
		return 0, err
	}

	return s.forgetSession(id)
}

// sessionFor is the stored session of the header h, created when it is new. A
// different session that had the same file before is gone.
func (s *Store) sessionFor(h *header, file transcript, done *Progress) (*known, error) {
	err := s.run(
		`INSERT INTO session(source, name, directory, path, size, modified, read, tail) VALUES(?1,?2,?3,?4,0,0,0,x'')
		ON CONFLICT(source, name) DO UPDATE SET directory=?3, path=?4`,
		nil,
		file.source,
		h.ID,
		h.Directory,
		file.path,
	)
	if err != nil {
		return nil, err
	}

	sessions, err := s.sessions()
	if err != nil {
		return nil, err
	}

	var found *known

	for i := range sessions {
		switch k := &sessions[i]; {
		case k.source == file.source && k.name == h.ID:
			found = k
		case k.path == file.path:
			messages, err := s.forgetSession(k.id)
			if err != nil {
				return nil, err
			}

			done.Forgotten += messages
		}
	}

	for _, directory := range h.directories() {
		directory = filepath.Clean(directory)
		names := []string{directory}

		if target, _, err := follow(s.Disk, directory); err == nil {
			names = append(names, target)
		}

		for _, name := range names {
			if err = s.run("INSERT OR IGNORE INTO place VALUES(?,?)", nil, found.id, name); err != nil {
				return nil, err
			}
		}
	}

	return found, nil
}

// tailLength is how many bytes before the place reading ended are compared to
// see that the transcript only grew.
const tailLength = 4 << 10

// titleLength is omp's title line, which it changes in place.
const titleLength = 256

// follow reads on from where the last refresh ended. When what was there has
// changed (omp rewrote the file), it reads all of it again and deletes what the
// transcript no longer has.
func (s *Store) follow(
	ctx context.Context, k *known, file transcript, input *os.File, until time.Time, done *Progress,
) error {
	tail, err := tailAt(input, k.read)
	if err != nil {
		return err
	}

	from := k.read
	if from == 0 || !bytes.Equal(tail, k.tail) {
		from = 0
	}

	existing := map[place]*stored{}
	position := int64(0)

	if from == 0 {
		if existing, err = s.stored(k.id); err != nil {
			return err
		}
	} else if position, err = s.number("SELECT coalesce(max(position),0) FROM turn WHERE session=?", k.id); err != nil {
		return err
	}

	// What the assistant said last can ask for a password; the reply is one,
	// typed or pasted.
	var reply string

	asked, err := s.lastReply(k.id, position)
	if err != nil {
		return err
	}

	// A rewritten transcript is read whole, to know what is no longer in it.
	stop := func() bool {
		return len(existing) == 0 && (ctx.Err() != nil || !until.IsZero() && time.Now().After(until))
	}

	if _, err = input.Seek(from, io.SeekStart); err != nil {
		return err
	}

	end, damaged, whole, err := read(input, from, stop, func(t *statement) error {
		if len(existing) > 0 && ctx.Err() != nil {
			return ctx.Err() // nothing of this reading is kept
		}

		switch t.kind {
		case KindReply:
			asked, reply = t.text, ""
		case KindMessage, KindUnproven, KindPasted:
			if reply != "" && reply != t.entry {
				asked = ""
			}

			// "One moment" leaves the question open.
			waiting := false
			if t.text != pastedMark {
				t.text, waiting = redact.Reply(asked, t.text)
			}

			if !waiting {
				reply = t.entry
			}
		}

		position++
		at := place{t.entry, t.part}

		if old := existing[at]; old != nil && old.same(t) {
			delete(existing, at)

			return s.run("UPDATE turn SET position=? WHERE id=?", nil, position, old.id)
		} else if old != nil {
			delete(existing, at)

			if _, err := s.deleteTurns("id=?", old.id); err != nil {
				return err
			}
		}

		// Each entry has an ID of its own; one that comes twice is damaged.
		twice, err := s.number(
			"SELECT count(*) FROM turn WHERE session=? AND entry=? AND part=?",
			k.id,
			t.entry,
			t.part,
		)
		if err != nil {
			return err
		}

		if twice > 0 {
			done.Damaged++

			return nil
		}

		done.Added++

		return s.add(k.id, position, t)
	})
	if err != nil {
		return err
	}

	done.Damaged += damaged

	for _, old := range existing {
		if _, err = s.deleteTurns("id=?", old.id); err != nil {
			return err
		}

		done.Forgotten++
	}

	if tail, err = tailAt(input, end); err != nil {
		return err
	}

	if !whole {
		done.Unread++
		file.size = -1 // looks changed to the next refresh
	}

	return s.run("UPDATE session SET size=?, modified=?, read=?, tail=? WHERE id=?", nil,
		file.size, file.modified, end, tail, k.id)
}

// lastReply is the assistant's text a transcript was left at, "" when the
// person has answered it, by more than "one moment".
func (s *Store) lastReply(session, position int64) (string, error) {
	if position == 0 {
		return "", nil
	}

	turn, err := s.number(
		"SELECT id FROM turn WHERE session=? AND kind='reply' ORDER BY position DESC LIMIT 1",
		session,
	)
	if err != nil || turn == 0 {
		return "", err
	}

	asked, err := s.assemble(turn, func(int64, string, string) {})
	if err != nil {
		return "", err
	}

	var since []int64

	err = s.run(`SELECT id FROM turn WHERE session=?1 AND position>(SELECT position FROM turn WHERE id=?2)`,
		func(row *sqlite3.Stmt) error {
			since = append(since, row.ColumnInt64(0))

			return nil
		}, session, turn)
	if err != nil {
		return "", err
	}

	for _, id := range since {
		text, err := s.assemble(id, func(int64, string, string) {})
		if err != nil {
			return "", err
		}

		if _, waiting := redact.Reply(asked, text); !waiting {
			return "", nil
		}
	}

	return asked, nil
}

func tailAt(input io.ReaderAt, end int64) ([]byte, error) {
	from := max(end-tailLength, titleLength)
	if from >= end {
		return []byte{}, nil
	}

	body := make([]byte, end-from)
	if _, err := input.ReadAt(body, from); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	sum := sha256.Sum256(body)

	return sum[:], nil
}

type place struct {
	entry string
	part  int
}

type stored struct {
	id             int64
	kind, question string
	text           []byte
}

func (o *stored) same(t *statement) bool {
	return o.kind == t.kind && o.question == t.question && string(o.text) == t.text
}

func (s *Store) stored(session int64) (map[place]*stored, error) {
	found := map[place]*stored{}

	err := s.run(`SELECT t.entry, t.part, t.id, t.kind, p.question, p.start, p.text
		FROM turn t JOIN passage p ON p.turn=t.id WHERE t.session=? ORDER BY t.id, p.id`, func(row *sqlite3.Stmt) error {
		at := place{row.ColumnText(0), row.ColumnInt(1)}

		o := found[at]
		if o == nil {
			o = &stored{id: row.ColumnInt64(2), kind: row.ColumnText(3), question: row.ColumnText(4)}
			found[at] = o
		}

		o.text = append(o.text, row.ColumnRawText(6)[len(o.text)-row.ColumnInt(5):]...)

		return nil
	}, session)

	return found, err
}

// add stores a turn. A message copied from another session, as going back in a
// conversation does, brings its vectors along.
func (s *Store) add(session, position int64, t *statement) error {
	err := s.run("INSERT INTO turn(session, entry, part, position, time, kind) VALUES(?,?,?,?,?,?)", nil,
		session, t.entry, t.part, position, t.time.UnixMilli(), t.kind)
	if err != nil {
		return err
	}

	turn := s.db.LastInsertRowID()

	for _, at := range split(t.text) {
		text := t.text[at.start:at.end]

		err := s.run(
			"INSERT INTO passage(turn, start, question, text) VALUES(?,?,?,?)",
			nil,
			turn,
			at.start,
			t.question,
			text,
		)
		if err != nil {
			return err
		}

		id := s.db.LastInsertRowID()

		err = s.run("INSERT INTO word(rowid, question, text) VALUES(?,?,?)", nil, id, t.question, text)
		if err != nil {
			return err
		}

		err = s.run(
			`INSERT INTO vector SELECT ?1, v.value FROM turn t JOIN passage p ON p.turn=t.id JOIN vector v ON v.passage=p.id
			WHERE t.entry=?2 AND p.question=?3 AND p.text=?4 LIMIT 1`,
			nil,
			id,
			t.entry,
			t.question,
			text,
		)
		if err != nil {
			return err
		}

		if s.db.Changes() == 0 {
			if err = s.run("INSERT INTO pending VALUES(?)", nil, id); err != nil {
				return err
			}
		}
	}

	return nil
}

// batch is how many vectors are stored at once, so that an interruption loses
// little work.
const batch = 64

type job struct {
	id     int64
	text   string
	vector []byte
	err    error
}

// Embed gives the passages without a vector one, the newest first, until none
// is left or until is past; the zero time is no limit. report, when not nil,
// hears how many are done and how many there were.
func (s *Store) Embed(ctx context.Context, model *Loaded, until time.Time, report func(done, all int)) error {
	var jobs []job

	err := s.run(
		"SELECT p.id, p.question, p.text FROM pending JOIN passage p ON p.id=pending.passage ORDER BY p.id DESC",
		func(row *sqlite3.Stmt) error {
			jobs = append(jobs, job{id: row.ColumnInt64(0), text: meaning(row.ColumnText(1), row.ColumnText(2))})

			return nil
		},
	)
	if err != nil || len(jobs) == 0 {
		return err
	}

	work, stop := context.WithCancel(ctx)
	defer stop()

	if !until.IsZero() {
		work, stop = context.WithDeadline(work, until)
		defer stop()
	}

	todo, ready := make(chan job), make(chan job)

	go func() {
		defer close(todo)

		for _, j := range jobs {
			if work.Err() != nil {
				return // select would choose at random between this and a free worker
			}

			select {
			case todo <- j:
			case <-work.Done():
				return
			}
		}
	}()

	var workers sync.WaitGroup
	// Half the processors: the person's agents are at work on the others.
	for range min(len(jobs), max(1, runtime.GOMAXPROCS(0)/2)) {
		workers.Go(func() {
			encoder := model.NewEncoder()
			vector := make([]float32, model.Shape().Dim)

			for j := range todo {
				j.err = encoder.Embed(vector, j.text)

				j.vector = pack(vector)
				ready <- j
			}
		})
	}

	go func() {
		workers.Wait()
		close(ready)
	}()

	done, waiting := 0, make([]job, 0, batch)

	for j := range ready {
		if err = errors.Join(err, changed(j.err)); err != nil {
			stop()

			continue // the workers end what they began
		}

		if waiting = append(waiting, j); len(waiting) < batch {
			continue
		}

		if err = s.keepVectors(model, waiting); err != nil {
			stop()

			continue
		}

		done += len(waiting)
		waiting = waiting[:0]

		if report != nil {
			report(done, len(jobs))
		}
	}

	if err == nil {
		err = s.keepVectors(model, waiting)
	}

	if err == nil {
		err = ctx.Err()
	}

	return err
}

// keepVectors stores what the workers computed, unless the model's file is no
// longer the checked one: those vectors would be wrong for good.
func (s *Store) keepVectors(model *Loaded, jobs []job) error {
	if len(jobs) == 0 {
		return nil
	}

	if err := model.Unchanged(); err != nil {
		return err
	}

	return s.write(func() error {
		for _, j := range jobs {
			// Forgotten meanwhile by another hep, a passage gets no vector.
			err := s.run(
				"INSERT OR IGNORE INTO vector SELECT ?1, ?2 WHERE EXISTS (SELECT 1 FROM passage WHERE id=?1)",
				nil,
				j.id,
				j.vector,
			)
			if err != nil {
				return err
			}

			if err = s.run("DELETE FROM pending WHERE passage=?", nil, j.id); err != nil {
				return err
			}
		}

		return nil
	})
}

// meaning is the text a passage's vector stands for.
func meaning(question, text string) string {
	if question == "" {
		return text
	}

	return question + "\n" + text
}
