package history

import (
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3"
)

// Shown is a passage, or its whole message, with what it replies to.
type Shown struct {
	Turn

	Number int64  `json:"number"`
	Text   string `json:"text"`
	// Question is the form's question an answer is to. The assistant wrote it,
	// and the options the person chose from.
	Question string `json:"question,omitempty"`
	// Part of Parts is which passage of its message this is; 0 for all of it.
	Part  int `json:"part,omitempty"`
	Parts int `json:"parts"`
	// ReplyTo is what the other side said last before it.
	ReplyTo *Said `json:"in_reply_to,omitempty"`
}

// Said is a message quoted for context.
type Said struct {
	Number  int64     `json:"number"`
	Speaker string    `json:"speaker"`
	Time    time.Time `json:"time"`
	Text    string    `json:"text"`
	// Cut is whether Text leaves some of the message out.
	Cut bool `json:"cut,omitempty"`
}

// contextLength is about how many characters of what a passage replies to are
// shown unless all is asked for.
const contextLength = 600

// Show is the passage with that number, or with full its whole message.
func (s *Store) Show(number int64, full bool) (*Shown, error) {
	hit, _, err := s.passage(number)
	if err != nil {
		return nil, err
	}

	shown := &Shown{Turn: hit.Turn, Number: number}

	whole, err := s.assemble(hit.id, func(id int64, question, text string) {
		shown.Parts++
		shown.Question = question

		if id == number {
			shown.Part, shown.Text = shown.Parts, text
		}
	})
	if err != nil {
		return nil, err
	}

	if full || shown.Parts == 1 {
		shown.Part, shown.Text = 0, whole
	}

	if hit.Kind != KindAnswer {
		shown.ReplyTo, err = s.before(hit, full)
	}

	return shown, err
}

// assemble puts a turn's text together from its passages.
func (s *Store) assemble(turn int64, each func(id int64, question, text string)) (string, error) {
	var whole strings.Builder

	err := s.run(
		"SELECT id, question, start, text FROM passage WHERE turn=? ORDER BY id",
		func(row *sqlite3.Stmt) error {
			text := row.ColumnText(3)
			each(row.ColumnInt64(0), row.ColumnText(1), text)
			whole.WriteString(text[whole.Len()-row.ColumnInt(2):])

			return nil
		},
		turn,
	)

	return whole.String(), err
}

// before is what the other side said last before hit, in the order of the
// transcript.
func (s *Store) before(hit *Hit, full bool) (*Said, error) {
	other := "t.kind='reply'"
	if hit.Kind == KindReply {
		other = "t.kind IN ('message','answer')"
	}

	var (
		said *Said
		turn int64
	)

	err := s.run(`SELECT t.id, t.time, (SELECT min(id) FROM passage WHERE turn=t.id) FROM turn t
		WHERE t.session=? AND t.position<? AND `+other+` ORDER BY t.position DESC LIMIT 1`, func(row *sqlite3.Stmt) error {
		turn = row.ColumnInt64(0)
		said = &Said{Time: time.UnixMilli(row.ColumnInt64(1)).UTC(), Number: row.ColumnInt64(2), Speaker: "assistant"}

		return nil
	}, hit.session, hit.position)
	if err != nil || said == nil {
		return nil, err
	}

	var asked string

	said.Text, err = s.assemble(turn, func(_ int64, question, _ string) { asked = question })
	said.Text = meaning(asked, said.Text)

	if hit.Kind == KindReply {
		said.Speaker = "person"
	}

	if full {
		return said, err
	}

	// A person's request is at its start, an assistant's question at its end.
	if end := forward(said.Text, 0, contextLength); end < len(said.Text) {
		said.Cut = true

		if hit.Kind == KindReply {
			said.Text = said.Text[:end]
		} else {
			said.Text = said.Text[backward(said.Text, len(said.Text), contextLength):]
		}
	}

	return said, err
}

// Match is how a quote compares with a message.
type Match int

const (
	// NoMatch is a quote that is not in the message.
	NoMatch Match = iota
	// SpacingDiffers is the same words with other spaces or line breaks.
	SpacingDiffers
	// Exact is the quote, letter for letter.
	Exact
)

// Quote compares quote with the whole message of the passage with that number.
// The question of a form is the assistant's and no part of the answer.
func (s *Store) Quote(number int64, quote string) (*Turn, Match, error) {
	hit, _, err := s.passage(number)
	if err != nil {
		return nil, NoMatch, err
	}

	text, err := s.assemble(hit.id, func(int64, string, string) {})
	if err != nil {
		return nil, NoMatch, err
	}

	switch {
	case strings.Contains(text, quote):
		return &hit.Turn, Exact, nil
	case strings.Contains(strings.Join(strings.Fields(text), " "), strings.Join(strings.Fields(quote), " ")):
		return &hit.Turn, SpacingDiffers, nil
	default:
		return &hit.Turn, NoMatch, nil
	}
}
