package embed

// UsePlain runs the products in plain Go, or in the processor's kernel where
// it has one, until the returned function runs.
func UsePlain(on bool) (restore func()) {
	before := plain
	plain = on || before

	return func() { plain = before }
}

// Tokens is what the model reads of text.
func (m *Model) Tokens(text string) []int32 { return m.vocab.tokenize(nil, text, m.shape.Tokens) }
