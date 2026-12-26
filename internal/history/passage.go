package history

import (
	"strings"
	"unicode/utf8"
)

// The size of a passage in characters, and how much of one the next repeats, so
// that a sentence at the border is whole in one of them.
const (
	passageLength  = 1200
	passageOverlap = 150
)

// span is a passage's place in its turn's text, in bytes.
type span struct{ start, end int }

// split cuts text into passages, at a line's or a word's end where one lies in
// a passage's second half.
func split(text string) []span {
	var spans []span

	for start := 0; ; {
		end := forward(text, start, passageLength)
		if end == len(text) {
			return append(spans, span{start, end})
		}

		half := forward(text, start, passageLength/2)
		if at := strings.LastIndexByte(text[half:end], '\n'); at >= 0 {
			end = half + at + 1
		} else if at = strings.LastIndexByte(text[half:end], ' '); at >= 0 {
			end = half + at + 1
		}

		spans = append(spans, span{start, end})
		start = backward(text, end, passageOverlap)
	}
}

func forward(text string, at, characters int) int {
	for ; characters > 0 && at < len(text); characters-- {
		_, size := utf8.DecodeRuneInString(text[at:])
		at += size
	}

	return at
}

func backward(text string, at, characters int) int {
	for ; characters > 0 && at > 0; characters-- {
		_, size := utf8.DecodeLastRuneInString(text[:at])
		at -= size
	}

	return at
}
