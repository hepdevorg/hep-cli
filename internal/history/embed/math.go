package embed

import (
	"math"
	"unsafe"
)

// dot2x4 sets dst[i*4+j] to the dot product of row i of a and row j of b over
// n floats, a positive multiple of 8, reading nothing past the last row's end.
func dot2x4(dst *[8]float32, a, b *float32, aStride, bStride, n int) {
	if plain {
		dot2x4Go(dst, a, b, aStride, bStride, n)
	} else {
		dot2x4Fast(dst, a, b, aStride, bStride, n)
	}
}

// dot2x4Go is dot2x4 for a processor without a kernel in assembly.
func dot2x4Go(dst *[8]float32, a, b *float32, aStride, bStride, n int) {
	as := unsafe.Slice(a, aStride+n)   //nolint:gosec // G103: the rows mulT took from its slices.
	bs := unsafe.Slice(b, 3*bStride+n) //nolint:gosec // G103: as above.

	for i := range 2 {
		x := as[i*aStride:][:n]

		for j := range 4 {
			y := bs[j*bStride:][:len(x)]

			var s0, s1, s2, s3 float32

			for k := 0; k+4 <= len(x); k += 4 {
				s0 += x[k] * y[k]
				s1 += x[k+1] * y[k+1]
				s2 += x[k+2] * y[k+2]
				s3 += x[k+3] * y[k+3]
			}

			dst[i*4+j] = s0 + s1 + s2 + s3
		}
	}
}

// mulT sets dst (rows x cols, its rows dstStride apart) to a times b
// transposed: dst[i][j] is the dot product of row i of a and row j of b over n
// floats. cols is a multiple of 4 and n of 8. The weights are read as the
// model file lays them out, so nothing is copied or packed.
func mulT(dst []float32, dstStride int, a []float32, aStride int, b []float32, bStride, rows, cols, n int) {
	var out [8]float32

	// Four rows of b stay in the nearest cache while all of a passes by.
	for j := 0; j < cols; j += 4 {
		right := &b[j*bStride:][:3*bStride+n][0]

		i := 0
		for ; i+1 < rows; i += 2 {
			dot2x4(&out, &a[i*aStride:][:aStride+n][0], right, aStride, bStride, n)

			first, second := (*[4]float32)(dst[i*dstStride+j:]), (*[4]float32)(dst[(i+1)*dstStride+j:])
			*first, *second = [4]float32(out[:4]), [4]float32(out[4:])
		}

		if i < rows {
			dot2x4(&out, &a[i*aStride:][:n][0], right, 0, bStride, n)
			*(*[4]float32)(dst[i*dstStride+j:]) = [4]float32(out[:4])
		}
	}
}

// e^x for x <= 0, within 4e-6 of it relatively, is rise(reduce(x)): the
// reduction by ln 2 in two parts and the polynomial of Cephes' expf. They are
// two functions because each is small enough to be inlined, which makes the
// loops over whole rows about three times faster.
func reduce(x float32) (rest, power float32) {
	x = max(x, -87.33)
	power = float32(int32(x*1.44269504088896341 - 0.5))

	return x - power*0.693359375 - power*-2.12194440e-4, power
}

func rise(x, power float32) float32 {
	y := ((((1.9875691500e-4*x+1.3981999507e-3)*x+8.3334519073e-3)*x+4.1665795894e-2)*x+
		1.6666665459e-1)*x + 5.0000001201e-1

	//nolint:gosec // G115: power is -126 to 0.
	return (y*x*x + x + 1) * math.Float32frombits(uint32(int32(power)+127)<<23)
}

// gelu multiplies each x of row by the normal distribution's cumulative
// probability at x, by Abramowitz and Stegun's erf 7.1.26 (3e-7 absolute).
func gelu(row []float32) {
	for i, x := range row {
		a := max(x, -x) * (1 / math.Sqrt2)
		t := 1 / (1 + 0.3275911*a)
		// The probability beyond |x|.
		beyond := 0.5 * t * (0.254829592 + t*(-0.284496736+t*(1.421413741+t*(-1.453152027+t*1.061405429))))
		beyond *= rise(reduce(-a * a))

		// x times beyond below zero, x times the rest above it.
		row[i] = max(x, 0) - max(x, -x)*beyond
	}
}

func softmax(row []float32) {
	top := row[0]
	for _, v := range row {
		top = max(top, v)
	}

	var sum float32

	for i, v := range row {
		e := rise(reduce(v - top))
		row[i] = e
		sum += e
	}

	sum = 1 / sum
	for i := range row {
		row[i] *= sum
	}
}

func layerNorm(row, scale, shift []float32) {
	var mean float32
	for _, v := range row {
		mean += v
	}

	mean /= float32(len(row))

	var variance float32

	for _, v := range row {
		variance += (v - mean) * (v - mean)
	}

	by := float32(1 / math.Sqrt(float64(variance/float32(len(row)))+1e-12))
	scale, shift = scale[:len(row)], shift[:len(row)]

	for i, v := range row {
		row[i] = (v-mean)*by*scale[i] + shift[i]
	}
}
