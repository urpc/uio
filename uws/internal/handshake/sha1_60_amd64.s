//go:build amd64 && !purego

#include "textflag.h"

// func cpuidHasSHANI() bool
// Reports CPUID(EAX=7, ECX=0).EBX[29] (Intel/AMD SHA-NI extension).
TEXT ·cpuidHasSHANI(SB), NOSPLIT, $0-1
	XORL AX, AX
	CPUID
	CMPL AX, $7
	JB   no_shani
	MOVL $7, AX
	XORL CX, CX
	CPUID
	SHRL $29, BX
	ANDL $1, BX
	MOVB BX, ret+0(FP)
	RET
no_shani:
	MOVB $0, ret+0(FP)
	RET

// func sha1Accept24SHANI(h *[5]uint32, key *byte)
// Computes SHA-1(key[:24] || "258EAFA5-E914-47DA-95CA-C5AB0DC85B11") in two
// blocks using SHA-NI (SSE/SSSE3/SSE4.1 encoding, no VEX transitions).
TEXT ·sha1Accept24SHANI(SB), NOSPLIT, $0-16
	MOVQ  h+0(FP), DI
	MOVQ  key+8(FP), SI

	MOVOU sha1ShaniABCD<>+0(SB), X0
	MOVOU sha1ShaniE<>+0(SB), X5
	MOVOU sha1ShaniShuf<>+0(SB), X7

	// Block 0: key[0..23] || "258EAFA5-E914-47DA-95CA-C5AB0DC85B11" || 0x80.
	MOVOU  (SI), X1
	PSHUFB X7, X1
	MOVQ   16(SI), X2
	MOVHPS sha1ShaniGuidHead<>+0(SB), X2
	PSHUFB X7, X2
	MOVOU  sha1ShaniB0X3<>+0(SB), X3
	MOVOU  sha1ShaniB0X4<>+0(SB), X4

	MOVL $2, CX

blockloop:
	MOVOA X5, X8
	MOVOA X0, X9

	// Rounds 0-3
	PADDD     X1, X5
	MOVOA     X0, X6
	SHA1RNDS4 $0x00, X5, X0

	// Rounds 4-7
	SHA1NEXTE X2, X6
	MOVOA     X0, X5
	SHA1RNDS4 $0x00, X6, X0
	SHA1MSG1  X2, X1

	// Rounds 8-11
	SHA1NEXTE X3, X5
	MOVOA     X0, X6
	SHA1RNDS4 $0x00, X5, X0
	SHA1MSG1  X3, X2
	PXOR      X3, X1

	// Rounds 12-15
	SHA1NEXTE X4, X6
	MOVOA     X0, X5
	SHA1MSG2  X4, X1
	SHA1RNDS4 $0x00, X6, X0
	SHA1MSG1  X4, X3
	PXOR      X4, X2

	// Rounds 16-19
	SHA1NEXTE X1, X5
	MOVOA     X0, X6
	SHA1MSG2  X1, X2
	SHA1RNDS4 $0x00, X5, X0
	SHA1MSG1  X1, X4
	PXOR      X1, X3

	// Rounds 20-23
	SHA1NEXTE X2, X6
	MOVOA     X0, X5
	SHA1MSG2  X2, X3
	SHA1RNDS4 $0x01, X6, X0
	SHA1MSG1  X2, X1
	PXOR      X2, X4

	// Rounds 24-27
	SHA1NEXTE X3, X5
	MOVOA     X0, X6
	SHA1MSG2  X3, X4
	SHA1RNDS4 $0x01, X5, X0
	SHA1MSG1  X3, X2
	PXOR      X3, X1

	// Rounds 28-31
	SHA1NEXTE X4, X6
	MOVOA     X0, X5
	SHA1MSG2  X4, X1
	SHA1RNDS4 $0x01, X6, X0
	SHA1MSG1  X4, X3
	PXOR      X4, X2

	// Rounds 32-35
	SHA1NEXTE X1, X5
	MOVOA     X0, X6
	SHA1MSG2  X1, X2
	SHA1RNDS4 $0x01, X5, X0
	SHA1MSG1  X1, X4
	PXOR      X1, X3

	// Rounds 36-39
	SHA1NEXTE X2, X6
	MOVOA     X0, X5
	SHA1MSG2  X2, X3
	SHA1RNDS4 $0x01, X6, X0
	SHA1MSG1  X2, X1
	PXOR      X2, X4

	// Rounds 40-43
	SHA1NEXTE X3, X5
	MOVOA     X0, X6
	SHA1MSG2  X3, X4
	SHA1RNDS4 $0x02, X5, X0
	SHA1MSG1  X3, X2
	PXOR      X3, X1

	// Rounds 44-47
	SHA1NEXTE X4, X6
	MOVOA     X0, X5
	SHA1MSG2  X4, X1
	SHA1RNDS4 $0x02, X6, X0
	SHA1MSG1  X4, X3
	PXOR      X4, X2

	// Rounds 48-51
	SHA1NEXTE X1, X5
	MOVOA     X0, X6
	SHA1MSG2  X1, X2
	SHA1RNDS4 $0x02, X5, X0
	SHA1MSG1  X1, X4
	PXOR      X1, X3

	// Rounds 52-55
	SHA1NEXTE X2, X6
	MOVOA     X0, X5
	SHA1MSG2  X2, X3
	SHA1RNDS4 $0x02, X6, X0
	SHA1MSG1  X2, X1
	PXOR      X2, X4

	// Rounds 56-59
	SHA1NEXTE X3, X5
	MOVOA     X0, X6
	SHA1MSG2  X3, X4
	SHA1RNDS4 $0x02, X5, X0
	SHA1MSG1  X3, X2
	PXOR      X3, X1

	// Rounds 60-63
	SHA1NEXTE X4, X6
	MOVOA     X0, X5
	SHA1MSG2  X4, X1
	SHA1RNDS4 $0x03, X6, X0
	SHA1MSG1  X4, X3
	PXOR      X4, X2

	// Rounds 64-67
	SHA1NEXTE X1, X5
	MOVOA     X0, X6
	SHA1MSG2  X1, X2
	SHA1RNDS4 $0x03, X5, X0
	SHA1MSG1  X1, X4
	PXOR      X1, X3

	// Rounds 68-71
	SHA1NEXTE X2, X6
	MOVOA     X0, X5
	SHA1MSG2  X2, X3
	SHA1RNDS4 $0x03, X6, X0
	PXOR      X2, X4

	// Rounds 72-75
	SHA1NEXTE X3, X5
	MOVOA     X0, X6
	SHA1MSG2  X3, X4
	SHA1RNDS4 $0x03, X5, X0

	// Rounds 76-79
	SHA1NEXTE X4, X6
	MOVOA     X0, X5
	SHA1RNDS4 $0x03, X6, X0

	// Add saved E0 and ABCD0.
	SHA1NEXTE X8, X5
	PADDD     X9, X0

	DECL CX
	JZ   done

	// Block 1: 15 zero words followed by bit length 480 (0x1e0 in dword0).
	PXOR  X1, X1
	PXOR  X2, X2
	PXOR  X3, X3
	MOVOU sha1ShaniB1X4<>+0(SB), X4
	JMP   blockloop

done:
	PSHUFD $0x1b, X0, X0
	MOVOU  X0, (DI)
	PEXTRD $0x03, X5, 16(DI)
	RET

// Initial ABCD in SHA-NI lane order [H3, H2, H1, H0].
DATA sha1ShaniABCD<>+0(SB)/4, $0x10325476
DATA sha1ShaniABCD<>+4(SB)/4, $0x98BADCFE
DATA sha1ShaniABCD<>+8(SB)/4, $0xEFCDAB89
DATA sha1ShaniABCD<>+12(SB)/4, $0x67452301
GLOBL sha1ShaniABCD<>(SB), RODATA, $16

// Initial E in dword3 [0, 0, 0, H4].
DATA sha1ShaniE<>+0(SB)/4, $0x00000000
DATA sha1ShaniE<>+4(SB)/4, $0x00000000
DATA sha1ShaniE<>+8(SB)/4, $0x00000000
DATA sha1ShaniE<>+12(SB)/4, $0xC3D2E1F0
GLOBL sha1ShaniE<>(SB), RODATA, $16

// 16-byte full reverse shuffle mask (big-endian bytes -> SHA-NI [W3,W2,W1,W0]).
DATA sha1ShaniShuf<>+0(SB)/8, $0x08090a0b0c0d0e0f
DATA sha1ShaniShuf<>+8(SB)/8, $0x0001020304050607
GLOBL sha1ShaniShuf<>(SB), RODATA, $16

// Raw ASCII "258EAFA5" for bytes 24..31 before PSHUFB.
DATA sha1ShaniGuidHead<>+0(SB)/8, $0x3541464145383532
GLOBL sha1ShaniGuidHead<>(SB), RODATA, $8

// Pre-shuffled Block 0 W[8..11] = [W11, W10, W9, W8] ("-E914-47DA-95CA-").
DATA sha1ShaniB0X3<>+0(SB)/4, $0x3543412d
DATA sha1ShaniB0X3<>+4(SB)/4, $0x44412d39
DATA sha1ShaniB0X3<>+8(SB)/4, $0x342d3437
DATA sha1ShaniB0X3<>+12(SB)/4, $0x2d453931
GLOBL sha1ShaniB0X3<>(SB), RODATA, $16

// Pre-shuffled Block 0 W[12..15] = [W15, W14, W13, W12] ("C5AB0DC85B11\x80").
DATA sha1ShaniB0X4<>+0(SB)/4, $0x80000000
DATA sha1ShaniB0X4<>+4(SB)/4, $0x35423131
DATA sha1ShaniB0X4<>+8(SB)/4, $0x30444338
DATA sha1ShaniB0X4<>+12(SB)/4, $0x43354142
GLOBL sha1ShaniB0X4<>(SB), RODATA, $16

// Pre-shuffled Block 1 W[12..15] = [480, 0, 0, 0].
DATA sha1ShaniB1X4<>+0(SB)/4, $0x000001e0
DATA sha1ShaniB1X4<>+4(SB)/4, $0x00000000
DATA sha1ShaniB1X4<>+8(SB)/4, $0x00000000
DATA sha1ShaniB1X4<>+12(SB)/4, $0x00000000
GLOBL sha1ShaniB1X4<>(SB), RODATA, $16
