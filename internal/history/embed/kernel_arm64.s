#include "textflag.h"

// func dot2x4Fast(dst *[8]float32, a, b *float32, aStride, bStride, n int)
//
// dst[i*4+j] = the dot product of row i of a (2 rows) and row j of b (4 rows)
// over n floats. n is a positive multiple of 8; strides are in floats.
TEXT ·dot2x4Fast(SB), NOSPLIT, $0-48
	MOVD dst+0(FP), R0
	MOVD a+8(FP), R1
	MOVD b+16(FP), R3
	MOVD aStride+24(FP), R7
	MOVD bStride+32(FP), R8
	MOVD n+40(FP), R9
	ADD  R7<<2, R1, R2
	ADD  R8<<2, R3, R4
	ADD  R8<<2, R4, R5
	ADD  R8<<2, R5, R6

	VEOR V0.B16, V0.B16, V0.B16
	VEOR V1.B16, V1.B16, V1.B16
	VEOR V2.B16, V2.B16, V2.B16
	VEOR V3.B16, V3.B16, V3.B16
	VEOR V4.B16, V4.B16, V4.B16
	VEOR V5.B16, V5.B16, V5.B16
	VEOR V6.B16, V6.B16, V6.B16
	VEOR V7.B16, V7.B16, V7.B16
	VEOR V8.B16, V8.B16, V8.B16
	VEOR V9.B16, V9.B16, V9.B16
	VEOR V10.B16, V10.B16, V10.B16
	VEOR V11.B16, V11.B16, V11.B16
	VEOR V12.B16, V12.B16, V12.B16
	VEOR V13.B16, V13.B16, V13.B16
	VEOR V14.B16, V14.B16, V14.B16
	VEOR V15.B16, V15.B16, V15.B16

loop:
	VLD1.P 32(R1), [V16.S4, V17.S4]
	VLD1.P 32(R2), [V18.S4, V19.S4]
	VLD1.P 32(R3), [V20.S4, V21.S4]
	VLD1.P 32(R4), [V22.S4, V23.S4]
	VLD1.P 32(R5), [V24.S4, V25.S4]
	VLD1.P 32(R6), [V26.S4, V27.S4]
	VFMLA  V20.S4, V16.S4, V0.S4
	VFMLA  V21.S4, V17.S4, V1.S4
	VFMLA  V22.S4, V16.S4, V2.S4
	VFMLA  V23.S4, V17.S4, V3.S4
	VFMLA  V24.S4, V16.S4, V4.S4
	VFMLA  V25.S4, V17.S4, V5.S4
	VFMLA  V26.S4, V16.S4, V6.S4
	VFMLA  V27.S4, V17.S4, V7.S4
	VFMLA  V20.S4, V18.S4, V8.S4
	VFMLA  V21.S4, V19.S4, V9.S4
	VFMLA  V22.S4, V18.S4, V10.S4
	VFMLA  V23.S4, V19.S4, V11.S4
	VFMLA  V24.S4, V18.S4, V12.S4
	VFMLA  V25.S4, V19.S4, V13.S4
	VFMLA  V26.S4, V18.S4, V14.S4
	VFMLA  V27.S4, V19.S4, V15.S4
	SUBS   $8, R9, R9
	BNE    loop

	// Add up the lanes: FADDP Vm.4S, Vn.4S, Vd.4S, which the assembler lacks.
	WORD $0x6E21D400 // faddp v0.4s, v0.4s, v1.4s
	WORD $0x6E23D442 // faddp v2.4s, v2.4s, v3.4s
	WORD $0x6E25D484 // faddp v4.4s, v4.4s, v5.4s
	WORD $0x6E27D4C6 // faddp v6.4s, v6.4s, v7.4s
	WORD $0x6E29D508 // faddp v8.4s, v8.4s, v9.4s
	WORD $0x6E2BD54A // faddp v10.4s, v10.4s, v11.4s
	WORD $0x6E2DD58C // faddp v12.4s, v12.4s, v13.4s
	WORD $0x6E2FD5CE // faddp v14.4s, v14.4s, v15.4s
	WORD $0x6E22D400 // faddp v0.4s, v0.4s, v2.4s
	WORD $0x6E26D484 // faddp v4.4s, v4.4s, v6.4s
	WORD $0x6E2AD508 // faddp v8.4s, v8.4s, v10.4s
	WORD $0x6E2ED58C // faddp v12.4s, v12.4s, v14.4s
	WORD $0x6E24D400 // faddp v0.4s, v0.4s, v4.4s
	WORD $0x6E2CD501 // faddp v1.4s, v8.4s, v12.4s
	VST1 [V0.S4, V1.S4], (R0)
	RET
