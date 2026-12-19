// Package jcs implements the JSON Canonicalization Scheme (JCS, RFC 8785).
//
// Canonicalize accepts only I-JSON (RFC 7493): valid UTF-8, no lone
// surrogates, no duplicate object member names and finite IEEE 754 numbers.
// Anything else is refused with ErrInvalid rather than repaired, because a
// hash over repaired bytes would no longer bind what the author wrote.
package jcs

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/bytedance/sonic"
)

// maxDepth bounds nesting so hostile input cannot exhaust the stack.
const maxDepth = 64

// ErrInvalid is returned for input that is not canonicalizable I-JSON.
var ErrInvalid = errors.New("jcs: input is not canonicalizable I-JSON")

// Canonicalize returns the RFC 8785 canonical form of one JSON text.
func Canonicalize(data []byte) ([]byte, error) {
	p := parser{data: data}
	p.space()

	out, err := p.value(make([]byte, 0, len(data)), 0)
	if err != nil {
		return nil, err
	}

	if p.space(); p.pos != len(p.data) {
		return nil, p.fail("trailing data")
	}

	return out, nil
}

// Marshal encodes a value as canonical JSON.
func Marshal(v any) ([]byte, error) {
	raw, err := sonic.ConfigStd.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	return Canonicalize(raw)
}

// Unmarshal requires the decoded value to encode back to the same canonical
// form. This prevents a permissive decoder from silently ignoring fields
// that contribute to a revision hash.
func Unmarshal(data []byte, v any) error {
	canonical, err := Canonicalize(data)
	if err != nil {
		return err
	}

	if err := sonic.ConfigStd.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	again, err := Marshal(v)
	if err != nil {
		return err
	}

	if !bytes.Equal(canonical, again) {
		return fmt.Errorf("%w: the document is not exactly the encoding of %T", ErrInvalid, v)
	}

	return nil
}

type parser struct {
	data []byte
	pos  int
}

func (p *parser) fail(reason string) error {
	return fmt.Errorf("%w: %s at offset %d", ErrInvalid, reason, p.pos)
}

func (p *parser) space() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *parser) value(dst []byte, depth int) ([]byte, error) {
	if p.pos >= len(p.data) {
		return dst, p.fail("unexpected end of input")
	}

	switch c := p.data[p.pos]; {
	case c == '{':
		return p.object(dst, depth+1)
	case c == '[':
		return p.array(dst, depth+1)
	case c == '"':
		s, err := p.str()
		if err != nil {
			return dst, err
		}

		return appendString(dst, s), nil
	case c == '-' || (c >= '0' && c <= '9'):
		return p.number(dst)
	default:
		for _, literal := range [...]string{"true", "false", "null"} {
			if len(p.data)-p.pos >= len(literal) && string(p.data[p.pos:p.pos+len(literal)]) == literal {
				p.pos += len(literal)

				return append(dst, literal...), nil
			}
		}

		return dst, p.fail("unexpected character")
	}
}

func (p *parser) array(dst []byte, depth int) ([]byte, error) {
	if depth > maxDepth {
		return dst, p.fail("nesting too deep")
	}

	p.pos++

	dst = append(dst, '[')

	if p.space(); p.pos < len(p.data) && p.data[p.pos] == ']' {
		p.pos++

		return append(dst, ']'), nil
	}

	for first := true; ; first = false {
		if !first {
			dst = append(dst, ',')
		}

		var err error

		p.space()

		if dst, err = p.value(dst, depth); err != nil {
			return dst, err
		}

		p.space()

		if p.pos >= len(p.data) {
			return dst, p.fail("unterminated array")
		}

		switch p.data[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++

			return append(dst, ']'), nil
		default:
			return dst, p.fail("expected ',' or ']'")
		}
	}
}

// member is one object member: its decoded name and its canonical value,
// held in the object's scratch buffer.
type member struct {
	name       string
	start, end int
}

func (p *parser) object(dst []byte, depth int) ([]byte, error) {
	if depth > maxDepth {
		return dst, p.fail("nesting too deep")
	}

	p.pos++

	if p.space(); p.pos < len(p.data) && p.data[p.pos] == '}' {
		p.pos++

		return append(dst, '{', '}'), nil
	}

	var (
		members []member
		values  []byte
	)

	for {
		p.space()

		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return dst, p.fail("expected member name")
		}

		name, err := p.str()
		if err != nil {
			return dst, err
		}

		if p.space(); p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return dst, p.fail("expected ':'")
		}

		p.pos++
		p.space()

		start := len(values)

		if values, err = p.value(values, depth); err != nil {
			return dst, err
		}

		members = append(members, member{name: name, start: start, end: len(values)})

		if p.space(); p.pos >= len(p.data) {
			return dst, p.fail("unterminated object")
		}

		if p.data[p.pos] == '}' {
			p.pos++

			break
		}

		if p.data[p.pos] != ',' {
			return dst, p.fail("expected ',' or '}'")
		}

		p.pos++
	}

	slices.SortFunc(members, func(a, b member) int { return compareUTF16(a.name, b.name) })

	dst = append(dst, '{')

	for i, m := range members {
		if i > 0 {
			if members[i-1].name == m.name {
				return dst, fmt.Errorf("%w: duplicate member name %q", ErrInvalid, m.name)
			}

			dst = append(dst, ',')
		}

		dst = appendString(dst, m.name)
		dst = append(dst, ':')
		dst = append(dst, values[m.start:m.end]...)
	}

	return append(dst, '}'), nil
}

// str decodes the string starting at the opening quote.
func (p *parser) str() (string, error) {
	p.pos++
	start := p.pos

	// Fast path: no escapes, all ASCII or valid UTF-8 without control bytes.
	for p.pos < len(p.data) {
		c := p.data[p.pos]
		if c == '"' {
			s := string(p.data[start:p.pos])
			p.pos++

			return s, nil
		}

		if c == '\\' || c < 0x20 {
			break
		}

		if c < utf8.RuneSelf {
			p.pos++

			continue
		}

		r, size := utf8.DecodeRune(p.data[p.pos:])
		if r == utf8.RuneError && size <= 1 {
			return "", p.fail("invalid UTF-8")
		}

		p.pos += size
	}

	buf := append([]byte(nil), p.data[start:p.pos]...)

	for p.pos < len(p.data) {
		c := p.data[p.pos]

		switch {
		case c == '"':
			p.pos++

			return string(buf), nil
		case c < 0x20:
			return "", p.fail("control character in string")
		case c == '\\':
			var err error
			if buf, err = p.escape(buf); err != nil {
				return "", err
			}
		case c < utf8.RuneSelf:
			buf = append(buf, c)
			p.pos++
		default:
			r, size := utf8.DecodeRune(p.data[p.pos:])
			if r == utf8.RuneError && size <= 1 {
				return "", p.fail("invalid UTF-8")
			}

			buf = append(buf, p.data[p.pos:p.pos+size]...)
			p.pos += size
		}
	}

	return "", p.fail("unterminated string")
}

func (p *parser) escape(buf []byte) ([]byte, error) {
	if p.pos+1 >= len(p.data) {
		return buf, p.fail("unterminated escape")
	}

	c := p.data[p.pos+1]
	p.pos += 2

	switch c {
	case '"', '\\', '/':
		return append(buf, c), nil
	case 'b':
		return append(buf, '\b'), nil
	case 'f':
		return append(buf, '\f'), nil
	case 'n':
		return append(buf, '\n'), nil
	case 'r':
		return append(buf, '\r'), nil
	case 't':
		return append(buf, '\t'), nil
	case 'u':
	default:
		return buf, p.fail("invalid escape")
	}

	r, ok := p.hex4()
	if !ok {
		return buf, p.fail("invalid \\u escape")
	}

	switch {
	case utf16.IsSurrogate(r) && r < 0xdc00:
		if p.pos+1 >= len(p.data) || p.data[p.pos] != '\\' || p.data[p.pos+1] != 'u' {
			return buf, p.fail("lone surrogate")
		}

		p.pos += 2

		low, ok := p.hex4()
		if !ok || low < 0xdc00 || low > 0xdfff {
			return buf, p.fail("lone surrogate")
		}

		r = utf16.DecodeRune(r, low)
	case utf16.IsSurrogate(r):
		return buf, p.fail("lone surrogate")
	}

	return utf8.AppendRune(buf, r), nil
}

func (p *parser) hex4() (rune, bool) {
	if len(p.data)-p.pos < 4 {
		return 0, false
	}

	var r rune

	for _, c := range p.data[p.pos : p.pos+4] {
		r <<= 4

		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			r |= rune(c - 'A' + 10)
		default:
			return 0, false
		}
	}

	p.pos += 4

	return r, true
}

// number checks the JSON number grammar, then serializes the IEEE 754
// double it denotes.
func (p *parser) number(dst []byte) ([]byte, error) {
	start := p.pos

	if p.data[p.pos] == '-' {
		p.pos++
	}

	switch {
	case p.pos < len(p.data) && p.data[p.pos] == '0':
		p.pos++
	case p.digits() == 0:
		return dst, p.fail("invalid number")
	}

	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++

		if p.digits() == 0 {
			return dst, p.fail("invalid number")
		}
	}

	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++

		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}

		if p.digits() == 0 {
			return dst, p.fail("invalid number")
		}
	}

	f, err := strconv.ParseFloat(string(p.data[start:p.pos]), 64)
	if err != nil {
		return dst, p.fail("number out of IEEE 754 range")
	}

	return appendNumber(dst, f)
}

func (p *parser) digits() int {
	n := 0

	for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
		p.pos++
		n++
	}

	return n
}

// appendNumber appends f as ECMAScript's Number.prototype.toString does
// (ECMA-262 Number::toString, which RFC 8785 §3.2.2.3 adopts).
func appendNumber(dst []byte, f float64) ([]byte, error) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dst, fmt.Errorf("%w: %v is not a JSON number", ErrInvalid, f)
	}

	if f == 0 {
		return append(dst, '0'), nil
	}

	if f < 0 {
		dst = append(dst, '-')
		f = -f
	}

	// Shortest round-tripping digits, as "d.ddde±x" or "de±x".
	var scratch [32]byte

	b := strconv.AppendFloat(scratch[:0], f, 'e', -1, 64)
	e := slices.Index(b, 'e')

	exp, err := strconv.Atoi(string(b[e+1:]))
	if err != nil {
		return dst, fmt.Errorf("%w: %w", ErrInvalid, err)
	}

	var digitBuf [24]byte

	digits := append(digitBuf[:0], b[0])
	if e > 1 {
		digits = append(digits, b[2:e]...)
	}

	k, n := len(digits), exp+1

	switch {
	case k <= n && n <= 21:
		dst = append(dst, digits...)
		for range n - k {
			dst = append(dst, '0')
		}
	case 0 < n && n <= 21:
		dst = append(dst, digits[:n]...)
		dst = append(dst, '.')
		dst = append(dst, digits[n:]...)
	case -6 < n && n <= 0:
		dst = append(dst, '0', '.')
		for range -n {
			dst = append(dst, '0')
		}

		dst = append(dst, digits...)
	default:
		dst = append(dst, digits[0])
		if k > 1 {
			dst = append(dst, '.')
			dst = append(dst, digits[1:]...)
		}

		dst = append(dst, 'e')
		if n-1 >= 0 {
			dst = append(dst, '+')
		}

		dst = strconv.AppendInt(dst, int64(n-1), 10)
	}

	return dst, nil
}

// appendString appends s as a JSON string with the RFC 8785 §3.2.2.2
// escapes: the two-character forms for \b \t \n \f \r " \, lowercase \u00xx
// for other control characters, and everything else as literal UTF-8.
func appendString(dst []byte, s string) []byte {
	const hexDigits = "0123456789abcdef"

	dst = append(dst, '"')

	for i := range len(s) {
		c := s[i]

		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\r':
			dst = append(dst, '\\', 'r')
		default:
			if c < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			} else {
				dst = append(dst, c)
			}
		}
	}

	return append(dst, '"')
}

// compareUTF16 orders two valid UTF-8 strings by their UTF-16 code units,
// the member-name order of RFC 8785 §3.2.3.
func compareUTF16(a, b string) int {
	for a != "" && b != "" {
		ra, sa := utf8.DecodeRuneInString(a)
		rb, sb := utf8.DecodeRuneInString(b)

		if ra != rb {
			ua, ub := firstUnit(ra), firstUnit(rb)
			if ua != ub {
				return int(ua) - int(ub)
			}

			// Same high surrogate: the low surrogates order as the runes do.
			if ra < rb {
				return -1
			}

			return 1
		}

		a, b = a[sa:], b[sb:]
	}

	return len(a) - len(b)
}

func firstUnit(r rune) rune {
	if r >= 0x10000 {
		hi, _ := utf16.EncodeRune(r)

		return hi
	}

	return r
}
