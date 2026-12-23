package wsev

import (
	"encoding/binary"
	"math/bits"
)

// rotatedMaskKey converts a 4-byte RFC 6455 masking key and byte offset into a
// little-endian uint32 rotated so that byte i of the payload always XORs with
// byte (i & 3) of the returned key.
func rotatedMaskKey(mask [4]byte, offset int) uint32 {
	k := binary.LittleEndian.Uint32(mask[:])
	if r := offset & 3; r != 0 {
		k = bits.RotateLeft32(k, -r*8)
	}
	return k
}

// cipher applies the RFC 6455 XOR masking key in-place starting at offset.
func cipher(payload []byte, mask [4]byte, offset int) {
	maskBytes(payload, mask, offset)
}

// maskBytes applies the RFC 6455 XOR mask to payload in-place.
func maskBytes(payload []byte, mask [4]byte, offset int) {
	if len(payload) == 0 {
		return
	}
	maskXOR(payload, payload, rotatedMaskKey(mask, offset))
}

// maskBytesCopy copies src into dst while applying the RFC 6455 XOR mask in a single pass.
// len(dst) must be >= len(src).
func maskBytesCopy(dst, src []byte, mask [4]byte, offset int) {
	if len(src) == 0 {
		return
	}
	maskXOR(dst, src, rotatedMaskKey(mask, offset))
}

// maskXORGeneric is the portable pure-Go 4x-unrolled 64-bit XOR implementation.
func maskXORGeneric(dst, src []byte, key uint32) {
	n := len(src)
	if n == 0 {
		return
	}

	k64 := uint64(key) | uint64(key)<<32
	i := 0

	for ; i+32 <= n; i += 32 {
		v0 := binary.LittleEndian.Uint64(src[i:i+8]) ^ k64
		v1 := binary.LittleEndian.Uint64(src[i+8:i+16]) ^ k64
		v2 := binary.LittleEndian.Uint64(src[i+16:i+24]) ^ k64
		v3 := binary.LittleEndian.Uint64(src[i+24:i+32]) ^ k64
		binary.LittleEndian.PutUint64(dst[i:i+8], v0)
		binary.LittleEndian.PutUint64(dst[i+8:i+16], v1)
		binary.LittleEndian.PutUint64(dst[i+16:i+24], v2)
		binary.LittleEndian.PutUint64(dst[i+24:i+32], v3)
	}

	for ; i+8 <= n; i += 8 {
		v := binary.LittleEndian.Uint64(src[i:i+8]) ^ k64
		binary.LittleEndian.PutUint64(dst[i:i+8], v)
	}

	if i+4 <= n {
		v := binary.LittleEndian.Uint32(src[i:i+4]) ^ key
		binary.LittleEndian.PutUint32(dst[i:i+4], v)
		i += 4
	}

	k := key
	for ; i < n; i++ {
		dst[i] = src[i] ^ byte(k)
		k >>= 8
	}
}
