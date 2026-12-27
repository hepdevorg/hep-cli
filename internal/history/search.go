package history

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/ncruces/go-sqlite3"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/redact"
)

// MaxHits is the most messages a search lists.
const MaxHits = 30

// fusion is the usual constant of reciprocal rank fusion.
const fusion = 60

// Turn is where a passage comes from.
type Turn struct {
	// Profile is the harness's profile it was said in: <harness>/<profile>.
	Profile   string    `json:"profile"`
	Session   string    `json:"session"`
	Entry     string    `json:"turn"`
	Time      time.Time `json:"time"`
	Directory string    `json:"directory"`
	Kind      string    `json:"kind"`
	// Speaker is "person" or "assistant".
	Speaker string `json:"speaker"`
	// Evidence is whether omp shows that the person typed this, or chose it in a
	// form; anything else only points to where evidence may be.
	Evidence bool `json:"evidence"`

	id, session, position int64
}

func (t *Turn) describe(kind string) {
	t.Kind, t.Speaker = kind, "person"
	if kind == KindReply {
		t.Speaker = "assistant"
	}

	t.Evidence = kind == KindMessage || kind == KindAnswer
}

// Hit is one message a search found.
type Hit struct {
	Turn

	// Number names the passage for Show and Quote.
	Number  int64  `json:"number"`
	Snippet string `json:"snippet"`
	// Copies counts the other sessions that have the same message: going back
	// in a conversation, or forking it, copies its beginning.
	Copies int `json:"copies,omitempty"`

	part, start int64
}

// pack is a unit vector as signed bytes, in a quarter of the room. Its cosine
// with the vector it stands for is at least 0.9996; that with another one can
// be off by about 0.002.
func pack(vector []float32) []byte {
	var top float32
	for _, v := range vector {
		top = max(top, v, -v)
	}

	packed := make([]byte, len(vector))
	for i, v := range vector {
		//nolint:gosec // G115: the same bits, unsigned.
		packed[i] = byte(int8(math.RoundToEven(float64(v / top * math.MaxInt8))))
	}

	return packed
}

// cosine compares a unit vector with a packed one.
func cosine(unit []float32, packed []byte) float32 {
	if len(packed) != len(unit) {
		return -1
	}

	var product, size float32

	for i, b := range unsafe.Slice((*int8)(unsafe.Pointer(&packed[0])), len(packed)) { //nolint:gosec // G103: the same bytes, signed.
		v := float32(b)
		product += v * unit[i]
		size += v * v
	}

	return product / float32(math.Sqrt(float64(size)))
}

// Search ranks messages by words and by meaning, and lists at most MaxHits,
// each once, by its best passage. vector is the question's.
func (s *Store) Search(question string, vector []float32) (hits []Hit, err error) {
	err = s.snapshot(func() error {
		if err := s.see(); err != nil {
			return err
		}

		worded, err := s.byWords(question)
		if err != nil {
			return err
		}

		near, err := s.byMeaning(vector)
		if err != nil {
			return err
		}

		hits, err = s.fuse(question, worded, near)

		return err
	})

	return hits, err
}

// see finds the visible passages, for the rankings to pass over all others.
func (s *Store) see() error {
	s.seen = nil

	if s.Visible == nil {
		return nil
	}

	last, err := s.number("SELECT coalesce(max(id),0) FROM passage")
	if err != nil {
		return err
	}

	s.seen = make([]uint64, last/64+1)
	condition, values := s.among("s.source")

	return s.run(
		"SELECT p.id FROM session s JOIN turn t ON t.session=s.id JOIN passage p ON p.turn=t.id WHERE "+condition,
		func(row *sqlite3.Stmt) error {
			id := row.ColumnInt64(0)
			s.seen[id/64] |= 1 << (id % 64)

			return nil
		},
		values...)
}

func (s *Store) sees(id int64) bool {
	return s.Visible == nil || id/64 < int64(len(s.seen)) && s.seen[id/64]&(1<<(id%64)) != 0
}

// located is a ranked passage, the best of its message.
type located struct {
	hit  *Hit
	text string
}

// side is one ranking of messages, each by its best passage, up to MaxHits.
type side struct {
	seen map[spoken]bool
	list []located
}

// errFull ends the reading of a ranking.
var errFull = errors.New("enough messages")

// take adds the next best passage unless its message is there already. It is
// errFull once there are enough messages.
func (s *Store) take(into *side, id int64) error {
	if !s.sees(id) {
		return nil
	}

	hit, text, err := s.passage(id)
	if err != nil {
		return err
	}

	if message := hit.spoken(); !into.seen[message] {
		into.seen[message] = true
		into.list = append(into.list, located{hit, text})
	}

	if len(into.list) == MaxHits {
		return errFull
	}

	return nil
}

func (s *Store) byMeaning(vector []float32) (*side, error) {
	near := &side{seen: map[spoken]bool{}}
	if vector == nil {
		return near, nil
	}

	type scored struct {
		id    int64
		score float32
	}

	var all []scored

	err := s.run("SELECT passage, value FROM vector", func(row *sqlite3.Stmt) error {
		if id := row.ColumnInt64(0); s.sees(id) {
			all = append(all, scored{id, cosine(vector, row.ColumnRawBlob(1))})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.SortFunc(
		all,
		func(a, b scored) int { return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.id, b.id)) },
	)

	for _, passage := range all {
		if err := s.take(near, passage.id); errors.Is(err, errFull) {
			break
		} else if err != nil {
			return nil, err
		}
	}

	return near, nil
}

// maxWords bounds how many of a question's words are looked for.
const maxWords = 64

// words are the different words of text, in its order, as the index takes them
// apart.
func words(text string) []string {
	split := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.M, r) }
	seen := map[string]bool{}

	return slices.DeleteFunc(strings.FieldsFunc(strings.ToLower(text), split), func(word string) bool {
		again := seen[word]
		seen[word] = true

		return again
	})
}

func (s *Store) byWords(question string) (*side, error) {
	worded := &side{seen: map[spoken]bool{}}

	all := words(question)
	if len(all) == 0 {
		return worded, nil
	}

	// Letters and digits only, each a quoted string: no query syntax gets in.
	query := `"` + strings.Join(all[:min(len(all), maxWords)], `" OR "`) + `"`

	err := s.run("SELECT rowid FROM word WHERE word MATCH ? ORDER BY rank", func(row *sqlite3.Stmt) error {
		return s.take(worded, row.ColumnInt64(0))
	}, query)
	if errors.Is(err, errFull) {
		err = nil
	}

	return worded, err
}

// spoken identifies what was said, across sessions: a fork keeps the entry and
// time of what it copies. A message, what was pasted into it, and each answer of
// a form are parts of their own.
type spoken struct {
	entry      string
	time, part int64
}

func (h *Hit) spoken() spoken { return spoken{h.Entry, h.Time.UnixMilli(), h.part} }

func (s *Store) fuse(question string, sides ...*side) ([]Hit, error) {
	type found struct {
		located

		score float64
		rank  int
	}

	messages := map[spoken]*found{}

	var order []*found

	for _, ranking := range sides {
		for i, l := range ranking.list {
			f := messages[l.hit.spoken()]
			if f == nil {
				f = &found{rank: math.MaxInt}
				messages[l.hit.spoken()] = f
				order = append(order, f)
			}

			// The side that ranks the message higher says which passage it is;
			// words do when both agree.
			if i < f.rank {
				f.rank, f.located = i, l
			}

			f.score += 1 / float64(fusion+i+1)
		}
	}

	slices.SortStableFunc(order, func(a, b *found) int { return cmp.Compare(b.score, a.score) })
	order = order[:min(len(order), MaxHits)]

	texts := make([]string, len(order))
	for i, f := range order {
		texts[i] = f.text
	}

	snippets := snippets(question, texts)
	hits := make([]Hit, len(order))

	for i, f := range order {
		hit, err := s.original(f.hit)
		if err != nil {
			return nil, err
		}

		hits[i] = *hit
		hits[i].Snippet = snippets[i]
	}

	return hits, nil
}

// original is hit in the first session that has it, with how many others do.
func (s *Store) original(hit *Hit) (*Hit, error) {
	var (
		first    int64
		sessions int
	)

	condition, values := s.among("s.source")

	err := s.run(`SELECT p.id FROM turn t JOIN session s ON s.id=t.session JOIN passage p ON p.turn=t.id
		WHERE t.entry=? AND t.time=? AND t.part=? AND p.start=? AND `+condition+` ORDER BY s.name`, func(row *sqlite3.Stmt) error {
		if sessions == 0 {
			first = row.ColumnInt64(0)
		}

		sessions++

		return nil
	}, append([]any{hit.Entry, hit.Time.UnixMilli(), hit.part, hit.start}, values...)...)
	if err != nil {
		return nil, err
	}

	if first != hit.Number {
		if hit, _, err = s.passage(first); err != nil {
			return nil, err
		}
	}

	hit.Copies = sessions - 1

	return hit, nil
}

// passage reads a passage's place and what its snippet is taken from.
func (s *Store) passage(id int64) (*Hit, string, error) {
	var (
		hit  *Hit
		text string
	)

	err := s.run(
		`SELECT s.name, t.entry, t.time, s.directory, t.kind, t.id, t.session, t.position, p.question, p.text, t.part, p.start, s.source
		FROM passage p JOIN turn t ON t.id=p.turn JOIN session s ON s.id=t.session WHERE p.id=?`,
		func(row *sqlite3.Stmt) error {
			// One of another profile is no passage to who asks.
			if s.Visible != nil && !slices.Contains(s.Visible, row.ColumnText(12)) {
				return nil
			}

			hit = &Hit{Number: id, Turn: Turn{
				Profile:   row.ColumnText(12),
				Session:   row.ColumnText(0),
				Entry:     row.ColumnText(1),
				Time:      time.UnixMilli(row.ColumnInt64(2)).UTC(),
				Directory: redact.Credentials(row.ColumnText(3)),
				id:        row.ColumnInt64(5),
				session:   row.ColumnInt64(6),
				position:  row.ColumnInt64(7),
			}}
			hit.part, hit.start = row.ColumnInt64(10), row.ColumnInt64(11)
			hit.describe(row.ColumnText(4))
			text = meaning(row.ColumnText(8), row.ColumnText(9))

			return nil
		},
		id,
	)
	if err == nil && hit == nil {
		err = exit.New(exit.NotFound, "no passage has that number; `hep history search` lists the numbers")
	}

	return hit, text, err
}

// snippetLength is about how many characters of a message a search shows.
const snippetLength = 200

// snippets takes from each text the sentence that has most of the question,
// rare words counting more, with what follows it while there is room.
func snippets(question string, texts []string) []string {
	asked := words(question)
	weights := make([]float64, len(asked))

	for i, word := range asked {
		in := 0

		for _, text := range texts {
			if hasWord(strings.ToLower(text), word) {
				in++
			}
		}

		weights[i] = math.Log(1 + float64(len(texts)+1)/float64(in+1))
	}

	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = snippet(text, asked, weights)
	}

	return out
}

func snippet(text string, asked []string, weights []float64) string {
	best, at := -1.0, 0

	for start, sentence := range sentences(text) {
		score, folded := 0.0, strings.ToLower(sentence)

		for i, word := range asked {
			if hasWord(folded, word) {
				score += weights[i]
			}
		}

		if score > best {
			best, at = score, start
		}
	}

	from := text[at:]
	// A sentence longer than a snippet starts at the first word asked for.
	if end := forward(from, 0, snippetLength); end < len(from) {
		first := len(from)

		for i, word := range asked {
			if found := strings.Index(from, word); found >= 0 && weights[i] > math.Ln2 {
				first = min(first, found)
			}
		}

		if first < len(from) && first > end {
			from = "…" + from[backward(from, first, snippetLength/4):]
		}
	}

	line := strings.Join(strings.Fields(from), " ")
	if end := forward(line, 0, snippetLength); end < len(line) {
		if space := strings.LastIndexByte(line[:end], ' '); space > end/2 {
			end = space
		}

		line = line[:end] + "…"
	}

	return line
}

// sentences yields the sentences of text with where they start.
func sentences(text string) func(yield func(int, string) bool) {
	return func(yield func(int, string) bool) {
		start := 0

		for i, r := range text {
			next := i + utf8.RuneLen(r)
			if r != '\n' &&
				(!strings.ContainsRune(".!?…", r) || next < len(text) && text[next] != ' ' && text[next] != '\n') {
				continue
			}

			if strings.TrimSpace(text[start:next]) != "" && !yield(start, text[start:next]) {
				return
			}

			start = next
		}

		if strings.TrimSpace(text[start:]) != "" {
			yield(start, text[start:])
		}
	}
}

// hasWord reports whether text has a word that begins as word does, up to its
// ending: "decided" finds "decide" and "deciding".
func hasWord(text, word string) bool {
	stem := word
	if n := utf8.RuneCountInString(word); n > 4 {
		stem = word[:forward(word, 0, max(4, n-3))]
	}

	for at := 0; ; {
		found := strings.Index(text[at:], stem)
		if found < 0 {
			return false
		}

		at += found
		if before, _ := utf8.DecodeLastRuneInString(
			text[:at],
		); at == 0 ||
			!unicode.IsLetter(before) && !unicode.IsDigit(before) {
			if stem != word {
				return true
			}

			// A short word counts only whole.
			after, _ := utf8.DecodeRuneInString(text[at+len(stem):])
			if !unicode.IsLetter(after) && !unicode.IsDigit(after) {
				return true
			}
		}

		at += len(stem)
	}
}
