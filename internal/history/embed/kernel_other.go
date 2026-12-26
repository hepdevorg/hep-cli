//go:build !amd64 && !arm64

package embed

// plain is whether the products run in Go: there is no assembly for this processor.
var plain = true

func dot2x4Fast(dst *[8]float32, a, b *float32, aStride, bStride, n int) {
	dot2x4Go(dst, a, b, aStride, bStride, n)
}
