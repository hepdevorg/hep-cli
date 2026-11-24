// Package edit changes one setting in another program's configuration file (JSON with
// comments, YAML or TOML) and leaves every byte it does not manage as it was: unknown
// keys, comments, ordering, indentation, line endings and a missing final newline.
//
// Every edit is checked before it is returned: the result must parse, hold the intended
// value, and hold everything else the original held. An edit that would fail that check
// returns ErrLayout instead of a damaged document.
package edit

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
)

// ErrLayout reports that the file defines the target in a form the editor cannot change
// safely (a YAML flow mapping, TOML dotted keys or an inline table defining the target, a
// JSON path through a non-object, ...). Callers tell the person to edit the file by hand.
var ErrLayout = errors.New("the file defines this setting in a layout hep cannot change safely")

var (
	errEmptyPath   = errors.New("edit: empty path")
	errOverlap     = errors.New("edit: overlapping changes")
	errInvalidJSON = errors.New("edit: value is not valid JSON")
)

// errMismatch wraps ErrLayout: the edited document would not hold what was intended.
func errMismatch(format string) error {
	return fmt.Errorf("%w: the edited %s would not hold the intended value", ErrLayout, format)
}

// errBroken wraps ErrLayout: the edited document would not parse.
func errBroken(format string, err error) error {
	return fmt.Errorf("%w: the edited %s would not parse: %w", ErrLayout, format, err)
}

// splice replaces src[start:end] with text.
type splice struct {
	start, end int
	text       []byte
}

// apply returns a new slice holding src with the splices applied. Overlapping deletions
// merge; any other overlap is an error. A deletion running to the end of a src without a
// final newline also takes the line terminator before it, so the result lacks one too.
func apply(src []byte, splices []splice) ([]byte, error) {
	slices.SortStableFunc(splices, func(a, b splice) int { return cmp.Compare(a.start, b.start) })

	merged := make([]splice, 0, len(splices))
	grow := 0

	for _, s := range splices {
		n := len(merged)
		deletions := n > 0 && len(s.text) == 0 && len(merged[n-1].text) == 0

		if n > 0 && (s.start < merged[n-1].end || (deletions && s.start == merged[n-1].end)) {
			last := &merged[n-1]

			if !deletions {
				return nil, errOverlap
			}

			last.end = max(last.end, s.end)

			continue
		}

		merged = append(merged, s)
		grow += len(s.text)
	}

	if err := keepMissingNewline(src, merged); err != nil {
		return nil, err
	}

	out := make([]byte, 0, len(src)+grow)
	prev := 0

	for _, s := range merged {
		out = append(out, src[prev:s.start]...)
		out = append(out, s.text...)
		prev = s.end
	}

	return append(out, src[prev:]...), nil
}

// keepMissingNewline extends a deletion that ends a src lacking a final newline back over the
// terminator ending the line before it. When a replacement ends right there, its text loses
// its final terminator instead.
func keepMissingNewline(src []byte, merged []splice) error {
	n := len(merged)
	if n == 0 || endsWithNewline(src) {
		return nil
	}

	last := &merged[n-1]
	if len(last.text) > 0 || last.end != len(src) || last.start == 0 || src[last.start-1] != '\n' {
		return nil
	}

	if n > 1 && merged[n-2].end == last.start {
		prev := &merged[n-2]
		if !bytes.HasSuffix(prev.text, []byte("\n")) {
			return errOverlap
		}

		prev.text = bytes.TrimSuffix(bytes.TrimSuffix(prev.text, []byte("\n")), []byte("\r"))

		return nil
	}

	last.start--
	if last.start > 0 && src[last.start-1] == '\r' {
		last.start--
	}

	return nil
}

// newline returns the line terminator src uses: CRLF when its first line ends with one.
func newline(src []byte) string {
	if i := bytes.IndexByte(src, '\n'); i > 0 && src[i-1] == '\r' {
		return "\r\n"
	}

	return "\n"
}

func endsWithNewline(src []byte) bool {
	return len(src) > 0 && src[len(src)-1] == '\n'
}

// isBlank reports whether b holds only spaces, tabs and line breaks.
func isBlank(b []byte) bool {
	for _, c := range b {
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return false
		}
	}

	return true
}

// lineStart returns the offset of the first byte of the line holding off.
func lineStart(src []byte, off int) int {
	return bytes.LastIndexByte(src[:off], '\n') + 1
}

// lineEnd returns the offset of the line terminator ('\n' or the '\r' of "\r\n") ending the
// line holding off, or len(src) when that line is the last and has none.
func lineEnd(src []byte, off int) int {
	i := bytes.IndexByte(src[off:], '\n')
	if i < 0 {
		return len(src)
	}

	i += off
	if i > off && src[i-1] == '\r' {
		i--
	}

	return i
}

// nextLine returns the offset just past the line terminator ending the line holding off, or
// len(src).
func nextLine(src []byte, off int) int {
	i := bytes.IndexByte(src[off:], '\n')
	if i < 0 {
		return len(src)
	}

	return off + i + 1
}

// indentOf returns the leading spaces and tabs of the line holding off.
func indentOf(src []byte, off int) []byte {
	start := lineStart(src, off)
	end := start

	for end < len(src) && (src[end] == ' ' || src[end] == '\t') {
		end++
	}

	return src[start:end]
}

// firstOnLine reports whether only spaces and tabs precede off on its line.
func firstOnLine(src []byte, off int) bool {
	return lineStart(src, off)+len(indentOf(src, off)) == off
}

// blankLineAt reports whether the line starting at off exists and holds only whitespace.
func blankLineAt(src []byte, off int) bool {
	return off < len(src) && isBlank(src[off:lineEnd(src, off)])
}

// removeLines widens the whole-line span [start, end) for deletion. With blankSep, a blank
// line that separated the span from what came before goes with it when nothing but a blank
// line or the end of the file follows (a span at the start of the file takes a following
// blank line instead). apply handles a span that ends a file lacking a final newline.
func removeLines(src []byte, start, end int, blankSep bool) (from, to int) {
	from, to = start, end
	atEOF := end == len(src)

	if blankSep {
		switch {
		case start > 0:
			prev := lineStart(src, start-1)
			if (atEOF || blankLineAt(src, end)) && blankLineAt(src, prev) {
				from = prev
			}
		case !atEOF && blankLineAt(src, end):
			to = nextLine(src, end)
		}
	}

	return from, to
}
