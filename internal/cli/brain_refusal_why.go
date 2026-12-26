package cli

import (
	"regexp"
	"strings"

	"github.com/bytedance/sonic"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	// brainReasonBytes is the most of Brain's words hep shows for the whole
	// refusal, brainFieldReasonBytes for one field.
	brainReasonBytes      = 400
	brainFieldReasonBytes = 200
)

var (
	// brainQuoted is something Brain's words quote.
	// An apostrophe after a letter or digit, as in "can't", opens no quote.
	brainQuoted = regexp.MustCompile("(?:^|[^\\p{L}\\p{N}])'([^']{3,})'|\"([^\"]{3,})\"|`([^`]{3,})`|" +
		"\u201c([^\u201d]{3,})\u201d")
	// brainValueToken is a word that may be a value: it has a digit or an @.
	brainValueToken = regexp.MustCompile(`[^\s,;:()]*[0-9@][^\s,;:()]*`)
	// brainFixedWords are request fields that take one of a few words, such
	// as an evidence type, which Brain's words name without leaking anything.
	brainFixedWords = map[string]bool{
		"type": true, "relationship": true, "action": true, "outcome": true, "kind": true, "verdict": true,
	}
)

// brainRefusalWhy adds what Brain said about the refusal to base: its words,
// and each field it named with its words on it, in text and in --json.
// Brain's words are untrusted: made safe for a terminal and cut short. For
// quarantined, Brain builds them from fixed text that never holds the
// value; for any other refusal, words that may repeat something the request
// sent are left out, so a refused value, which may be personal or secret, is
// not printed.
func brainRefusalWhy(base error, problem *brainclient.Problem, sent []byte) error {
	safe := problem.Code == "quarantined"
	request, values := brainSentValues(sent)

	why := func(text string, limit int) string {
		text = strings.TrimSpace(text)
		if text == "" || len(text) > 4096 || !safe && brainRepeatsRequest(text, request, values) {
			return ""
		}

		return truncateUTF8(text, limit)
	}

	reason := why(problem.Detail, brainReasonBytes)
	fields := make([]problemField, 0, len(problem.Reasons))

	for _, refused := range problem.Reasons {
		fields = append(fields, problemField{Path: refused.Field, Message: why(refused.Message, brainFieldReasonBytes)})
	}

	if len(fields) == 0 && reason == "" {
		return base
	}

	message := base.Error()
	if strings.Contains(strings.ToLower(reason), "nothing was saved") {
		message = strings.Replace(message, ", and nothing was saved", "", 1)
	}

	var text strings.Builder

	text.WriteString(message)

	// Commands Brain names are its words, not hep's suggestions.
	if reason != "" {
		text.WriteString("\nBrain says: " + quotedText(reason))
	}

	for _, field := range fields {
		text.WriteString("\n  " + field.Path)

		if field.Message != "" {
			text.WriteString(": " + quotedText(field.Message))
		}
	}

	return &apiFailure{
		code: exit.CodeOf(base), problem: problem.Code, message: text.String(), fields: fields,
		facts: problemFacts{Reason: reason},
	}
}

// brainRepeatsRequest reports whether Brain's words may hold something the
// request sent: a whole value it sent, or a quoted piece or a word with a
// digit or an @ that appears anywhere in it. A field name hep sent, such as
// evidence[2].ref, doesn't count.
func brainRepeatsRequest(text, request string, values []string) bool {
	lower := strings.ToLower(text)

	for _, value := range values {
		if strings.Contains(lower, value) {
			return true
		}
	}

	var pieces []string

	for _, quoted := range brainQuoted.FindAllStringSubmatch(lower, -1) {
		pieces = append(pieces, quoted[1]+quoted[2]+quoted[3]+quoted[4])
	}

	for _, token := range brainValueToken.FindAllString(lower, -1) {
		if !brainProblemField.MatchString(strings.Trim(token, ".")) {
			pieces = append(pieces, strings.Trim(token, ".!?'\"`\u201c\u201d\u2026"))
		}
	}

	// Shortening may have cut away the digits that give a value away.
	pieces = append(pieces, brainShortenedToken.FindAllString(lower, -1)...)

	// Brain may shorten a value ("ghp_abc…" or "ghp_ab...89"): each part
	// around the ellipsis counts.
	for _, piece := range pieces {
		for _, part := range brainEllipsis.Split(piece, -1) {
			if part = strings.TrimSpace(part); len(part) >= 3 && strings.Contains(request, part) {
				return true
			}
		}
	}

	return false
}

var (
	// brainEllipsis is where Brain may have shortened a value.
	brainEllipsis = regexp.MustCompile(`\.{2,}|\x{2026}`)
	// brainShortenedToken is a word that touches an ellipsis.
	brainShortenedToken = regexp.MustCompile(`[^\s,;:()'"` + "`" + `\x{201c}\x{201d}]*(?:\.{2,}|\x{2026})` +
		`[^\s,;:()'"` + "`" + `\x{201c}\x{201d}]*`)
)

// brainProblemField is a field name such as evidence[2].ref.
var brainProblemField = regexp.MustCompile(`^[a-z_]+(\[[0-9]{1,3}\])?(\.[a-z_]+(\[[0-9]{1,3}\])?)*$`)

// brainSentValues are everything the request sent, decoded and in lower
// case, to search Brain's words against (JSON escapes such as \u00fc are
// what Brain reads, not what it says), and the strings that could be a
// value: long ones, and short ones with a digit or an @. Fields that take
// one of a few words, such as type, aren't values.
func brainSentValues(sent []byte) (string, []string) {
	var request any
	if sonic.Unmarshal(sent, &request) != nil {
		return strings.ToLower(string(sent)), nil
	}

	var (
		text   strings.Builder
		values []string
	)

	var collect func(key string, value any)

	collect = func(key string, value any) {
		switch v := value.(type) {
		case string:
			word := strings.ToLower(strings.TrimSpace(v))
			text.WriteString(word + "\n")

			if !brainFixedWords[key] && (len(word) >= 8 || len(word) >= 4 && strings.ContainsAny(word, "0123456789@")) {
				values = append(values, word)
			}
		case []any:
			for _, item := range v {
				collect(key, item)
			}
		case map[string]any:
			for name, item := range v {
				collect(name, item)
			}
		}
	}

	collect("", request)

	return text.String(), values
}
