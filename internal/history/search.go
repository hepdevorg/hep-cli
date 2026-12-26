package history

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/ncruces/go-sqlite3"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// MaxHits is the most messages a search lists.
const MaxHits = 30

const (
	// candidates is how many passages each side ranks: enough for MaxHits
	// messages when several passages are of the same one.
	candidates = 10 * MaxHits
	// fusion is the usual constant of reciprocal rank fusion.
	fusion = 60
)

// Turn is where a passage comes from.
type Turn struct {
	Session   string    `json:"session"`
	Entry     string    `json:"turn"`
	Time      time.Time `json:"time"`
	Directory string    `json:"directory"`
	Kind      string    `json:"kind"`
	// Speaker is "person" or "assistant".
	Speaker string `json:"speaker"`
	// Evidence is whether these are the person's own words; anything else only
	// points to where evidence may be.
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
}

// pack is a unit vector as signed bytes, which keeps its direction within
// 0.0004 of the cosine in a quarter of the room.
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
func (s *Store) Search(question string, vector []float32) ([]Hit, error) {
	near, err := s.byMeaning(vector)
	if err != nil {
		return nil, err
	}

	worded, err := s.byWords(question)
	if err != nil {
		return nil, err
	}

	return s.fuse(question, worded, near)
}

func (s *Store) byMeaning(vector []float32) ([]int64, error) {
	type scored struct {
		id    int64
		score float32
	}

	best := make([]scored, 0, 2*candidates)
	nearest := func(a, b scored) int { return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.id, b.id)) }

	err := s.run("SELECT passage, value FROM vector", func(row *sqlite3.Stmt) error {
		if len(best) == cap(best) {
			slices.SortFunc(best, nearest)
			best = best[:candidates]
		}

		best = append(best, scored{row.ColumnInt64(0), cosine(vector, row.ColumnRawBlob(1))})

		return nil
	})

	slices.SortFunc(best, nearest)

	ids := make([]int64, 0, candidates)
	for _, b := range best[:min(len(best), candidates)] {
		ids = append(ids, b.id)
	}

	return ids, err
}

// maxWords bounds how many of a question's words are looked for.
const maxWords = 64

func words(text string) []string {
	split := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.M, r) }
	found := strings.FieldsFunc(strings.ToLower(text), split)
	slices.Sort(found)

	return slices.Compact(found)
}

func (s *Store) byWords(question string) ([]int64, error) {
	all := words(question)
	if len(all) == 0 {
		return nil, nil
	}

	var ids []int64

	// Letters and digits only, each a quoted string: no query syntax gets in.
	query := `"` + strings.Join(all[:min(len(all), maxWords)], `" OR "`) + `"`

	return ids, s.run("SELECT rowid FROM word WHERE word MATCH ? ORDER BY rank LIMIT ?", func(row *sqlite3.Stmt) error {
		ids = append(ids, row.ColumnInt64(0))

		return nil
	}, query, candidates)
}

// spoken identifies a message across sessions: a fork keeps the entry and time
// of what it copies.
type spoken struct {
	entry string
	time  int64
}

func (s *Store) fuse(question string, sides ...[]int64) ([]Hit, error) {
	type found struct {
		hit   Hit
		text  string
		score float64
		rank  int
	}

	messages := map[spoken]*found{}

	var order []*found

	for _, side := range sides {
		seen := map[spoken]bool{}

		for _, id := range side {
			if len(seen) == MaxHits {
				break
			}

			hit, text, err := s.passage(id)
			if err != nil {
				return nil, err
			}

			message := spoken{hit.Entry, hit.Time.UnixMilli()}
			if seen[message] {
				continue
			}

			seen[message] = true

			f := messages[message]
			if f == nil {
				f = &found{rank: math.MaxInt}
				messages[message] = f
				order = append(order, f)
			}

			// The side that ranks the message higher says which passage it is;
			// words do when both agree.
			if len(seen) < f.rank {
				f.rank, f.hit, f.text = len(seen), *hit, text
			}

			f.score += 1 / float64(fusion+len(seen))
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
		f.hit.Snippet = snippets[i]
		hits[i] = f.hit
	}

	return hits, nil
}

// passage reads a passage's place and what its snippet is taken from.
func (s *Store) passage(id int64) (*Hit, string, error) {
	var (
		hit  *Hit
		text string
	)

	err := s.run(`SELECT s.name, t.entry, t.time, s.directory, t.kind, t.id, t.session, t.position, p.question, p.text
		FROM passage p JOIN turn t ON t.id=p.turn JOIN session s ON s.id=t.session WHERE p.id=?`, func(row *sqlite3.Stmt) error {
		hit = &Hit{Number: id, Turn: Turn{
			Session: row.ColumnText(0),
			Entry:   row.ColumnText(1),
			Time:    time.UnixMilli(row.ColumnInt64(2)).UTC(),
			Directory: row.ColumnText(
				3,
			),
			id:       row.ColumnInt64(5),
			session:  row.ColumnInt64(6),
			position: row.ColumnInt64(7),
		}}
		hit.describe(row.ColumnText(4))
		text = meaning(row.ColumnText(8), row.ColumnText(9))

		return nil
	}, id)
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
