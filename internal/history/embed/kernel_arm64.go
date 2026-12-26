package embed

// plain is whether the products run in Go: every arm64 processor has NEON.
var plain = false

//go:noescape
func dot2x4Fast(dst *[8]float32, a, b *float32, aStride, bStride, n int)
