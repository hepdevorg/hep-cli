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
	// ReplyTo is what the other side said last before it, and Followed what it
	// said next: after an assistant's proposal, that is where the person decided.
	ReplyTo  *Said `json:"in_reply_to,omitempty"`
	Followed *Said `json:"followed_by,omitempty"`
}

// Said is a message quoted for context.
type Said struct {
	Number  int64     `json:"number"`
	Speaker string    `json:"speaker"`
	Time    time.Time `json:"time"`
	Text    string    `json:"text"`
	// Cut is whether Text leaves some of the message out.
	Cut bool `json:"cut,omitempty"`

	whole string
}

// contextLength is about how many characters of what comes before and after a
// passage are shown unless all is asked for.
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

	// What an answer to a form replies to is the form's question.
	if hit.Kind != KindAnswer {
		if shown.ReplyTo, err = s.said(hit, "t.position<? ORDER BY t.position DESC", full); err != nil {
			return nil, err
		}

		if shown.ReplyTo != nil && hit.Kind != KindReply && !full {
			shown.ReplyTo.keep(false) // an assistant's question is at its end
		}
	}

	shown.Followed, err = s.said(hit, "t.position>? ORDER BY t.position", full)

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

// said is what the other side of hit said nearest to it, as the condition and
// order on the transcript's position pick it: all answers of a form together.
func (s *Store) said(hit *Hit, nearest string, full bool) (*Said, error) {
	other, speaker := "'reply'", "assistant"
	if hit.Kind == KindReply {
		other, speaker = "'message','answer'", "person"
	}

	var (
		said  *Said
		entry string
	)

	err := s.run(
		"SELECT t.entry, t.time FROM turn t WHERE t.kind IN ("+other+") AND t.session=? AND "+nearest+" LIMIT 1",
		func(row *sqlite3.Stmt) error {
			entry = row.ColumnText(0)
			said = &Said{Time: time.UnixMilli(row.ColumnInt64(1)).UTC(), Speaker: speaker}

			return nil
		},
		hit.session,
		hit.position,
	)
	if err != nil || said == nil {
		return nil, err
	}

	var turns []int64

	err = s.run("SELECT id FROM turn t WHERE t.kind IN ("+other+") AND session=? AND entry=? ORDER BY part",
		func(row *sqlite3.Stmt) error {
			turns = append(turns, row.ColumnInt64(0))

			return nil
		}, hit.session, entry)
	if err != nil {
		return nil, err
	}

	parts := make([]string, len(turns))

	for i, turn := range turns {
		asked := ""

		text, err := s.assemble(turn, func(id int64, question, _ string) {
			asked = question

			if said.Number == 0 {
				said.Number = id
			}
		})
		if err != nil {
			return nil, err
		}

		parts[i] = meaning(asked, text)
	}

	said.whole = strings.Join(parts, "\n")
	said.Text = said.whole

	if !full {
		said.keep(true)
	}

	return said, nil
}

// keep cuts what is shown to its beginning or its end.
func (s *Said) keep(beginning bool) {
	end := forward(s.whole, 0, contextLength)
	if s.Cut = end < len(s.whole); !s.Cut {
		return
	}

	s.Text = s.whole[:end]
	if !beginning {
		s.Text = s.whole[backward(s.whole, len(s.whole), contextLength):]
	}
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
