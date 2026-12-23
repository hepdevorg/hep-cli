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

// SameETag reports whether etag names head: the item's ETag is its head in
// quotes. Without a head (today's Brain) only the tag's form is checked.
func SameETag(etag, head string) bool {
	return ValidETag(etag) && (head == "" || etag == `"`+head+`"`)
}
