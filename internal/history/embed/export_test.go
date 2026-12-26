package embed

import "unsafe"

// UsePlain runs the products in plain Go, or in the processor's kernel where
// it has one, until the returned function runs.
func UsePlain(on bool) (restore func()) {
	before := plain
	plain = on || before

	return func() { plain = before }
}

// Tokens is what the model reads of text.
func (m *Model) Tokens(text string) []int32 { return m.vocab.tokenize(nil, text, m.shape.Tokens) }

// Gone is whether the model takes a panic for a fault in its file.
func (m *Model) Gone(fault any) bool { return m.gone(fault) }

// Mapped is an address inside the mapped file.
func (m *Model) Mapped() uintptr {
	return uintptr(unsafe.Pointer(&m.mapped[len(m.mapped)/2])) //nolint:gosec // G103: only its address counts.
}
