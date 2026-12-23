//go:build arm64

#include "textflag.h"

// func maskXORNEON(dst, src *byte, n int, key uint32)
TEXT ·maskXORNEON(SB), NOSPLIT, $0-28
	MOVD  dst+0(FP), R0
	MOVD  src+8(FP), R1
	MOVD  n+16(FP), R2
	MOVWU key+24(FP), R3

	VDUP R3, V0.S4

	CMP $64, R2
	BLO neon_loop16

neon_loop64:
	VLD1.P 64(R1), [V1.B16, V2.B16, V3.B16, V4.B16]
	VEOR   V0.B16, V1.B16, V1.B16
	VEOR   V0.B16, V2.B16, V2.B16
	VEOR   V0.B16, V3.B16, V3.B16
	VEOR   V0.B16, V4.B16, V4.B16
	VST1.P [V1.B16, V2.B16, V3.B16, V4.B16], 64(R0)
	SUB    $64, R2
	CMP    $64, R2
	BHS    neon_loop64

neon_loop16:
	CMP    $16, R2
	BLO    neon_scalar
	VLD1.P 16(R1), [V1.B16]
	VEOR   V0.B16, V1.B16, V1.B16
	VST1.P [V1.B16], 16(R0)
	SUB    $16, R2
	B      neon_loop16

neon_scalar:
	ORR R3<<32, R3, R4

	CMP   $8, R2
	BLO   neon_tail4
	MOVD.P 8(R1), R5
	EOR   R4, R5, R5
	MOVD.P R5, 8(R0)
	SUB   $8, R2

neon_tail4:
	CMP    $4, R2
	BLO    neon_tail1
	MOVWU.P 4(R1), R5
	EORW   R3, R5, R5
	MOVW.P R5, 4(R0)
	SUB    $4, R2

neon_tail1:
	CBZ R2, neon_done

neon_loop1:
	MOVBU.P 1(R1), R5
	EORW    R3, R5, R5
	MOVB.P  R5, 1(R0)
	RORW    $8, R3, R3
	SUB     $1, R2
	CBNZ    R2, neon_loop1

neon_done:
	RET
