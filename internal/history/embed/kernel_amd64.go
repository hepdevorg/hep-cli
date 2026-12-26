package embed

import "golang.org/x/sys/cpu"

// plain is whether the products run in Go, for processors without AVX2 and FMA.
var plain = !cpu.X86.HasAVX2 || !cpu.X86.HasFMA

//go:noescape
func dot2x4Fast(dst *[8]float32, a, b *float32, aStride, bStride, n int)
