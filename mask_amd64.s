//go:build amd64

#include "textflag.h"

// func maskXORAVX512(dst, src *byte, n int, key uint32)
TEXT ·maskXORAVX512(SB), NOSPLIT, $0-28
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVL key+24(FP), AX

	MOVD         AX, X0
	VPBROADCASTD X0, Z0

	CMPQ CX, $256
	JB   avx512_loop64

avx512_loop256:
	VMOVDQU64 0(SI), Z1
	VMOVDQU64 64(SI), Z2
	VMOVDQU64 128(SI), Z3
	VMOVDQU64 192(SI), Z4
	VPXORQ    Z0, Z1, Z1
	VPXORQ    Z0, Z2, Z2
	VPXORQ    Z0, Z3, Z3
	VPXORQ    Z0, Z4, Z4
	VMOVDQU64 Z1, 0(DI)
	VMOVDQU64 Z2, 64(DI)
	VMOVDQU64 Z3, 128(DI)
	VMOVDQU64 Z4, 192(DI)
	ADDQ      $256, SI
	ADDQ      $256, DI
	SUBQ      $256, CX
	CMPQ      CX, $256
	JAE       avx512_loop256

avx512_loop64:
	CMPQ      CX, $64
	JB        avx512_tail32
	VMOVDQU64 (SI), Z1
	VPXORQ    Z0, Z1, Z1
	VMOVDQU64 Z1, (DI)
	ADDQ      $64, SI
	ADDQ      $64, DI
	SUBQ      $64, CX
	JMP       avx512_loop64

avx512_tail32:
	CMPQ    CX, $32
	JB      avx512_tail16
	VMOVDQU (SI), Y1
	VPXOR   Y0, Y1, Y1
	VMOVDQU Y1, (DI)
	ADDQ    $32, SI
	ADDQ    $32, DI
	SUBQ    $32, CX

avx512_tail16:
	CMPQ    CX, $16
	JB      avx512_scalar
	VMOVDQU (SI), X1
	VPXOR   X0, X1, X1
	VMOVDQU X1, (DI)
	ADDQ    $16, SI
	ADDQ    $16, DI
	SUBQ    $16, CX

avx512_scalar:
	VZEROUPPER
	MOVQ AX, R8
	SHLQ $32, R8
	ORQ  R8, AX

	CMPQ CX, $8
	JB   avx512_tail4
	MOVQ (SI), DX
	XORQ AX, DX
	MOVQ DX, (DI)
	ADDQ $8, SI
	ADDQ $8, DI
	SUBQ $8, CX

avx512_tail4:
	CMPQ CX, $4
	JB   avx512_tail1
	MOVL (SI), DX
	XORL AX, DX
	MOVL DX, (DI)
	ADDQ $4, SI
	ADDQ $4, DI
	SUBQ $4, CX

avx512_tail1:
	TESTQ CX, CX
	JZ    avx512_done

avx512_loop1:
	MOVB (SI), DL
	XORB AL, DL
	MOVB DL, (DI)
	RORL $8, AX
	INCQ SI
	INCQ DI
	DECQ CX
	JNZ  avx512_loop1

avx512_done:
	RET

// func maskXORAVX2(dst, src *byte, n int, key uint32)
TEXT ·maskXORAVX2(SB), NOSPLIT, $0-28
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVL key+24(FP), AX

	MOVD         AX, X0
	VPBROADCASTD X0, Y0

	CMPQ CX, $128
	JB   avx2_loop32

avx2_loop128:
	VMOVDQU 0(SI), Y1
	VMOVDQU 32(SI), Y2
	VMOVDQU 64(SI), Y3
	VMOVDQU 96(SI), Y4
	VPXOR   Y0, Y1, Y1
	VPXOR   Y0, Y2, Y2
	VPXOR   Y0, Y3, Y3
	VPXOR   Y0, Y4, Y4
	VMOVDQU Y1, 0(DI)
	VMOVDQU Y2, 32(DI)
	VMOVDQU Y3, 64(DI)
	VMOVDQU Y4, 96(DI)
	ADDQ    $128, SI
	ADDQ    $128, DI
	SUBQ    $128, CX
	CMPQ    CX, $128
	JAE     avx2_loop128

avx2_loop32:
	CMPQ    CX, $32
	JB      avx2_tail16
	VMOVDQU (SI), Y1
	VPXOR   Y0, Y1, Y1
	VMOVDQU Y1, (DI)
	ADDQ    $32, SI
	ADDQ    $32, DI
	SUBQ    $32, CX
	JMP     avx2_loop32

avx2_tail16:
	CMPQ    CX, $16
	JB      avx2_scalar
	VMOVDQU (SI), X1
	VPXOR   X0, X1, X1
	VMOVDQU X1, (DI)
	ADDQ    $16, SI
	ADDQ    $16, DI
	SUBQ    $16, CX

avx2_scalar:
	VZEROUPPER
	MOVQ AX, R8
	SHLQ $32, R8
	ORQ  R8, AX

	CMPQ CX, $8
	JB   avx2_tail4
	MOVQ (SI), DX
	XORQ AX, DX
	MOVQ DX, (DI)
	ADDQ $8, SI
	ADDQ $8, DI
	SUBQ $8, CX

avx2_tail4:
	CMPQ CX, $4
	JB   avx2_tail1
	MOVL (SI), DX
	XORL AX, DX
	MOVL DX, (DI)
	ADDQ $4, SI
	ADDQ $4, DI
	SUBQ $4, CX

avx2_tail1:
	TESTQ CX, CX
	JZ    avx2_done

avx2_loop1:
	MOVB (SI), DL
	XORB AL, DL
	MOVB DL, (DI)
	RORL $8, AX
	INCQ SI
	INCQ DI
	DECQ CX
	JNZ  avx2_loop1

avx2_done:
	RET

// func maskXORSSE2(dst, src *byte, n int, key uint32)
TEXT ·maskXORSSE2(SB), NOSPLIT, $0-28
	MOVQ dst+0(FP), DI
	MOVQ src+8(FP), SI
	MOVQ n+16(FP), CX
	MOVL key+24(FP), AX

	MOVD   AX, X0
	PSHUFD $0, X0, X0

	CMPQ CX, $64
	JB   sse2_loop16

sse2_loop64:
	MOVOU 0(SI), X1
	MOVOU 16(SI), X2
	MOVOU 32(SI), X3
	MOVOU 48(SI), X4
	PXOR  X0, X1
	PXOR  X0, X2
	PXOR  X0, X3
	PXOR  X0, X4
	MOVOU X1, 0(DI)
	MOVOU X2, 16(DI)
	MOVOU X3, 32(DI)
	MOVOU X4, 48(DI)
	ADDQ  $64, SI
	ADDQ  $64, DI
	SUBQ  $64, CX
	CMPQ  CX, $64
	JAE   sse2_loop64

sse2_loop16:
	CMPQ  CX, $16
	JB    sse2_scalar
	MOVOU (SI), X1
	PXOR  X0, X1
	MOVOU X1, (DI)
	ADDQ  $16, SI
	ADDQ  $16, DI
	SUBQ  $16, CX
	JMP   sse2_loop16

sse2_scalar:
	MOVQ AX, R8
	SHLQ $32, R8
	ORQ  R8, AX

	CMPQ CX, $8
	JB   sse2_tail4
	MOVQ (SI), DX
	XORQ AX, DX
	MOVQ DX, (DI)
	ADDQ $8, SI
	ADDQ $8, DI
	SUBQ $8, CX

sse2_tail4:
	CMPQ CX, $4
	JB   sse2_tail1
	MOVL (SI), DX
	XORL AX, DX
	MOVL DX, (DI)
	ADDQ $4, SI
	ADDQ $4, DI
	SUBQ $4, CX

sse2_tail1:
	TESTQ CX, CX
	JZ    sse2_done

sse2_loop1:
	MOVB (SI), DL
	XORB AL, DL
	MOVB DL, (DI)
	RORL $8, AX
	INCQ SI
	INCQ DI
	DECQ CX
	JNZ  sse2_loop1

sse2_done:
	RET

// func isASCIIAVX2(p *byte, n int) bool
TEXT ·isASCIIAVX2(SB), NOSPLIT, $0-17
	MOVQ p+0(FP), SI
	MOVQ n+8(FP), CX

	CMPQ CX, $128
	JB   ascii_loop32

ascii_loop128:
	VMOVDQU   0(SI), Y0
	VMOVDQU   32(SI), Y1
	VMOVDQU   64(SI), Y2
	VMOVDQU   96(SI), Y3
	VPOR      Y1, Y0, Y0
	VPOR      Y3, Y2, Y2
	VPOR      Y2, Y0, Y0
	VPMOVMSKB Y0, AX
	TESTL     AX, AX
	JNZ       ascii_false_avx
	ADDQ      $128, SI
	SUBQ      $128, CX
	CMPQ      CX, $128
	JAE       ascii_loop128

ascii_loop32:
	CMPQ      CX, $32
	JB        ascii_tail
	VMOVDQU   (SI), Y0
	VPMOVMSKB Y0, AX
	TESTL     AX, AX
	JNZ       ascii_false_avx
	ADDQ      $32, SI
	SUBQ      $32, CX
	JMP       ascii_loop32

ascii_tail:
	VZEROUPPER
	MOVQ $0x8080808080808080, R8

ascii_loop8:
	CMPQ  CX, $8
	JB    ascii_loop1
	MOVQ  (SI), DX
	TESTQ R8, DX
	JNZ   ascii_false
	ADDQ  $8, SI
	SUBQ  $8, CX
	JMP   ascii_loop8

ascii_loop1:
	TESTQ CX, CX
	JZ    ascii_true
	MOVB  (SI), DL
	TESTB $0x80, DL
	JNZ   ascii_false
	INCQ  SI
	DECQ  CX
	JMP   ascii_loop1

ascii_true:
	MOVB $1, ret+16(FP)
	RET

ascii_false_avx:
	VZEROUPPER

ascii_false:
	MOVB $0, ret+16(FP)
	RET
