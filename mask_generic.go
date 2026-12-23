//go:build !amd64 && !arm64

package wsev

import "unicode/utf8"

func maskXOR(dst, src []byte, key uint32) {
	maskXORGeneric(dst, src, key)
}

func isValidUTF8(b []byte) bool {
	return utf8.Valid(b)
}
