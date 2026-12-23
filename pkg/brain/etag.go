package brain

// maxETag bounds an entry tag: Brain allows a head of up to 128 characters,
// plus its quotes.
const maxETag = 130

// ValidETag reports a quoted entry tag as Brain answers it: today's "3" or
// the opaque head form. It is never parsed; hep sends back what it read.
func ValidETag(etag string) bool {
	if len(etag) < 3 || len(etag) > maxETag || etag[0] != '"' || etag[len(etag)-1] != '"' {
		return false
	}

	for i := 1; i < len(etag)-1; i++ {
		if c := etag[i]; c < '!' || c > '~' || c == '"' || c == ',' {
			return false
		}
	}

	return true
}

// QuotedETag is value as an If-Match entry tag: a quoted ETag unchanged, or a
// head (an ETag without its quotes) quoted. ok is false for anything else.
func QuotedETag(value string) (string, bool) {
	if len(value) > 0 && value[0] == '"' {
		return value, ValidETag(value)
	}

	quoted := `"` + value + `"`

	return quoted, ValidETag(quoted)
}

// numericRevision is the revision today's numeric tag, such as "3", names,
// for display only; 0 for any other tag, which stays opaque.
func numericRevision(etag string) int64 {
	var revision int64

	for i := 1; i < len(etag)-1; i++ {
		c := etag[i]
		if c < '0' || c > '9' || (i == 1 && c == '0') || revision > (1<<62)/10 {
			return 0
		}

		revision = revision*10 + int64(c-'0')
	}

	if !ValidETag(etag) {
		return 0
	}

	return revision
}

// answerETag sets the receipt's ETag from Brain's answer: the header, or the
// head in quotes when Brain sends only the head. It reports whether the two
// agree.
func (r *Receipt) answerETag(header string) bool {
	switch {
	case header != "":
		r.ETag = header

		return SameETag(header, r.Head)
	case r.Head != "":
		r.ETag = `"` + r.Head + `"`

		return ValidETag(r.ETag)
	}

	return true
}

// SameETag reports whether etag names head: the item's ETag is its head in
// quotes. Without a head (today's Brain) only the tag's form is checked.
func SameETag(etag, head string) bool {
	return ValidETag(etag) && (head == "" || etag == `"`+head+`"`)
}
