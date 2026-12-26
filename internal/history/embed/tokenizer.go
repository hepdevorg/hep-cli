package embed

import (
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// maxWord is the most characters of a word WordPiece takes apart.
const maxWord = 100

// vocabulary is the model's tokens and the ids of the three it gives meaning.
type vocabulary struct {
	ids                 map[string]int32
	unknown, start, end int32
}

// readVocabulary reads vocab.txt: one token per line, its id the line number.
func readVocabulary(path string, size int) (vocabulary, error) {
	body, err := os.ReadFile(path) //nolint:gosec // G304: the vocabulary file hep downloaded and checked.
	if err != nil {
		return vocabulary{}, err
	}

	v := vocabulary{ids: make(map[string]int32, size)}

	var id int32
	for line := range strings.Lines(string(body)) {
		v.ids[strings.TrimSuffix(line, "\n")] = id
		id++
	}

	for token, into := range map[string]*int32{"[UNK]": &v.unknown, "[CLS]": &v.start, "[SEP]": &v.end} {
		known, ok := v.ids[token]
		if !ok || int(id) != size {
			return vocabulary{}, ErrModel
		}

		*into = known
	}

	return v, nil
}

// tokenize appends the ids of text as Hugging Face's BertNormalizer,
// BertPreTokenizer and WordPiece give them, between [CLS] and [SEP]. Of a text
// with more than limit ids it keeps the first ones and [SEP].
func (v *vocabulary) tokenize(ids []int32, text string, limit int) []int32 {
	ids = append(ids, v.start)

	var word strings.Builder

	flush := func() {
		if word.Len() > 0 {
			ids = v.pieces(ids, word.String())
			word.Reset()
		}
	}

	put := func(r rune) {
		switch {
		case unicode.IsSpace(r):
			flush()
		case r > unicode.MaxASCII && unicode.Is(unicode.Mn, r):
			// An accent, taken apart from its letter below.
		case punctuation(r) || ideograph(r):
			flush()
			word.WriteRune(r)
			flush()
		default:
			word.WriteRune(unicode.ToLower(r))
		}
	}

	var buffer [utf8.UTFMax]byte

	for _, r := range text {
		if len(ids) >= limit {
			break
		}

		switch {
		case r == 0 || r == utf8.RuneError || r != '\t' && r != '\n' && r != '\r' && unicode.In(r, unicode.C, unicode.Cn):
		case r <= unicode.MaxASCII:
			put(r)
		default:
			for _, part := range string(norm.NFD.Append(nil, buffer[:utf8.EncodeRune(buffer[:], r)]...)) {
				put(part)
			}
		}
	}

	flush()

	if len(ids) >= limit {
		ids = ids[:limit-1]
	}

	return append(ids, v.end)
}

// pieces appends the longest vocabulary pieces word splits into, or one
// unknown token when it does not.
func (v *vocabulary) pieces(ids []int32, word string) []int32 {
	if utf8.RuneCountInString(word) > maxWord {
		return append(ids, v.unknown)
	}

	whole := len(ids)
	piece := make([]byte, 0, len(word)+2)

	for start := 0; start < len(word); {
		piece = piece[:0]
		if start > 0 {
			piece = append(piece, "##"...)
		}

		prefix := len(piece)
		piece = append(piece, word[start:]...)

		for {
			if id, ok := v.ids[string(piece)]; ok {
				ids = append(ids, id)

				break
			}

			_, size := utf8.DecodeLastRune(piece[prefix:])
			piece = piece[:len(piece)-size]

			if len(piece) == prefix {
				return append(ids[:whole], v.unknown)
			}
		}

		start += len(piece) - prefix
	}

	return ids
}

func punctuation(r rune) bool {
	return r >= '!' && r <= '/' || r >= ':' && r <= '@' || r >= '[' && r <= '`' || r >= '{' && r <= '~' ||
		r > unicode.MaxASCII && unicode.IsPunct(r)
}

// ideograph reports the CJK blocks BERT takes as words of one character.
func ideograph(r rune) bool {
	return r >= 0x3400 && (r <= 0x4DBF || r >= 0x4E00 && r <= 0x9FFF || r >= 0xF900 && r <= 0xFAFF ||
		r >= 0x20000 && r <= 0x2A6DF || r >= 0x2A700 && r <= 0x2CEAF || r >= 0x2F800 && r <= 0x2FA1F)
}
