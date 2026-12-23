//go:build amd64

package wsev

import (
	"encoding/binary"
	"unicode/utf8"

	"golang.org/x/sys/cpu"
)

var (
	hasAVX512 = cpu.X86.HasAVX512F && cpu.X86.HasAVX2
	hasAVX2   = cpu.X86.HasAVX2
)

//go:noescape
func maskXORAVX512(dst, src *byte, n int, key uint32)

//go:noescape
func maskXORAVX2(dst, src *byte, n int, key uint32)

//go:noescape
func maskXORSSE2(dst, src *byte, n int, key uint32)

//go:noescape
func isASCIIAVX2(p *byte, n int) bool

func maskXOR(dst, src []byte, key uint32) {
	n := len(src)
	if n == 0 {
		return
	}

	if n < 16 {
		// Inline scalar fast path for tiny payloads to avoid assembly call overhead.
		i := 0
		if n >= 8 {
			k64 := uint64(key) | uint64(key)<<32
			binary.LittleEndian.PutUint64(dst[0:8], binary.LittleEndian.Uint64(src[0:8])^k64)
			i = 8
		}
		if i+4 <= n {
			binary.LittleEndian.PutUint32(dst[i:i+4], binary.LittleEndian.Uint32(src[i:i+4])^key)
			i += 4
		}
		k := key
		for ; i < n; i++ {
			dst[i] = src[i] ^ byte(k)
			k >>= 8
		}
		return
	}

	if hasAVX512 && n >= 64 {
		maskXORAVX512(&dst[0], &src[0], n, key)
		return
	}
	if hasAVX2 && n >= 32 {
		maskXORAVX2(&dst[0], &src[0], n, key)
		return
	}
	maskXORSSE2(&dst[0], &src[0], n, key)
}

func isValidUTF8(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if hasAVX2 && len(b) >= 32 && isASCIIAVX2(&b[0], len(b)) {
		return true
	}
	return utf8.Valid(b)
}
