package embed

import (
	"math"
	"math/rand/v2"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// guarded returns n floats whose last one ends at a page no one may read, so
// a kernel that reads a single byte past them faults.
func guarded(t *testing.T, n int) []float32 {
	t.Helper()

	page := unix.Getpagesize()
	size := (4*n + page - 1) / page * page

	mapped, err := unix.Mmap(-1, 0, size+page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := unix.Munmap(mapped); err != nil {
			t.Error(err)
		}
	})

	if err = unix.Mprotect(mapped[size:], unix.PROT_NONE); err != nil {
		t.Fatal(err)
	}

	return unsafe.Slice((*float32)(unsafe.Pointer(&mapped[size-4*n])), n) //nolint:gosec // G103: the mapping above.
}

// The kernel gives the exact products within float32 rounding at every length,
// stride and alignment, with its operands ending at an unreadable page and
// without writing outside its eight results. So does the plain Go path.
func TestKernelsAgainstExactProducts(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: repeatable test values.

	for n := 8; n <= 1536; n += 8 * (1 + n/128) {
		for _, spare := range []int{0, 1, 3, 8, 13} {
			aStride, bStride := n+spare, n+2*spare
			if spare == 8 {
				aStride = 0 // the last row of an odd number of rows
			}

			a, b := guarded(t, aStride+n), guarded(t, 3*bStride+n)
			for _, values := range [][]float32{a, b} {
				for i := range values {
					values[i] = float32(r.NormFloat64())
				}
			}

			for name, product := range map[string]func(*[8]float32, *float32, *float32, int, int, int){
				"chosen": dot2x4, "plain Go": dot2x4Go,
			} {
				framed := [10]float32{7, 0, 0, 0, 0, 0, 0, 0, 0, 7}
				product((*[8]float32)(framed[1:9]), &a[0], &b[0], aStride, bStride, n)

				if framed[0] != 7 || framed[9] != 7 {
					t.Fatalf("%s, n %d: wrote outside its results", name, n)
				}

				for i := range 2 {
					for j := range 4 {
						var want, size float64

						for k := range n {
							p := float64(a[i*aStride+k]) * float64(b[j*bStride+k])
							want += p
							size += math.Abs(p)
						}

						if got := float64(framed[1+i*4+j]); math.Abs(got-want) > size*float64(n)*0x1p-24 {
							t.Fatalf("%s, n %d, strides %d %d: row %d by row %d = %g; want %g",
								name, n, aStride, bStride, i, j, got, want)
						}
					}
				}
			}
		}
	}
}

// The approximations the package states for its own exp and GELU hold against
// the standard library's.
func TestApproximations(t *testing.T) {
	for x := -87.0; x <= 0; x += 0.0037 {
		got, want := float64(rise(reduce(float32(x)))), math.Exp(float64(float32(x)))
		if math.Abs(got-want) > 5e-6*want {
			t.Fatalf("exp(%g) = %g; want %g", x, got, want)
		}
	}

	for x := -12.0; x <= 12; x += 0.0013 {
		row := []float32{float32(x)}
		gelu(row)

		want := x / 2 * (1 + math.Erf(x/math.Sqrt2))
		if math.Abs(float64(row[0])-want) > 2e-6*max(1, math.Abs(x)) {
			t.Fatalf("gelu(%g) = %g; want %g", x, row[0], want)
		}
	}
}
