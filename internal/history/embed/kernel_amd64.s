#include "textflag.h"

// func dot2x4Fast(dst *[8]float32, a, b *float32, aStride, bStride, n int)
//
// dst[i*4+j] = the dot product of row i of a (2 rows) and row j of b (4 rows)
// over n floats. n is a positive multiple of 8; strides are in floats.
TEXT ·dot2x4Fast(SB), NOSPLIT, $0-48
	MOVQ dst+0(FP), DI
	MOVQ a+8(FP), SI
	MOVQ b+16(FP), R8
	MOVQ aStride+24(FP), AX
	MOVQ bStride+32(FP), BX
	MOVQ n+40(FP), CX
	LEAQ (SI)(AX*4), R12
	LEAQ (R8)(BX*4), R9
	LEAQ (R9)(BX*4), R10
	LEAQ (R10)(BX*4), R11
	SHLQ $2, CX
	XORQ DX, DX

	VXORPS Y0, Y0, Y0
	VXORPS Y1, Y1, Y1
	VXORPS Y2, Y2, Y2
	VXORPS Y3, Y3, Y3
	VXORPS Y4, Y4, Y4
	VXORPS Y5, Y5, Y5
	VXORPS Y6, Y6, Y6
	VXORPS Y7, Y7, Y7

loop:
	VMOVUPS     (SI)(DX*1), Y8
	VMOVUPS     (R12)(DX*1), Y9
	VMOVUPS     (R8)(DX*1), Y10
	VMOVUPS     (R9)(DX*1), Y11
	VMOVUPS     (R10)(DX*1), Y12
	VMOVUPS     (R11)(DX*1), Y13
	VFMADD231PS Y10, Y8, Y0
	VFMADD231PS Y11, Y8, Y1
	VFMADD231PS Y12, Y8, Y2
	VFMADD231PS Y13, Y8, Y3
	VFMADD231PS Y10, Y9, Y4
	VFMADD231PS Y11, Y9, Y5
	VFMADD231PS Y12, Y9, Y6
	VFMADD231PS Y13, Y9, Y7
	ADDQ        $32, DX
	CMPQ        DX, CX
	JLT         loop

	// Add up the lanes of four accumulators at a time.
	VHADDPS      Y1, Y0, Y0
	VHADDPS      Y3, Y2, Y2
	VHADDPS      Y2, Y0, Y0
	VEXTRACTF128 $1, Y0, X1
	VADDPS       X1, X0, X0
	VMOVUPS      X0, (DI)
	VHADDPS      Y5, Y4, Y4
	VHADDPS      Y7, Y6, Y6
	VHADDPS      Y6, Y4, Y4
	VEXTRACTF128 $1, Y4, X5
	VADDPS       X5, X4, X4
	VMOVUPS      X4, 16(DI)
	VZEROUPPER
	RET
