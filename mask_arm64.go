//go:build arm64

package wsev

import (
	"encoding/binary"
	"unicode/utf8"
)

//go:noescape
func maskXORNEON(dst, src *byte, n int, key uint32)

func maskXOR(dst, src []byte, key uint32) {
	n := len(src)
	if n == 0 {
		return
	}

	if n < 16 {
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

	maskXORNEON(&dst[0], &src[0], n, key)
}

func isValidUTF8(b []byte) bool {
	return utf8.Valid(b)
}
