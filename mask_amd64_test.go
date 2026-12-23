//go:build amd64

package wsev

import (
	"bytes"
	"math/rand"
	"testing"
)

func TestMaskAMD64AllKernels(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	mask := [4]byte{0xca, 0xfe, 0xba, 0xbe}

	raw := make([]byte, 1024)
	rng.Read(raw)

	type kernel struct {
		name    string
		enabled bool
		fn      func(dst, src *byte, n int, key uint32)
	}
	kernels := []kernel{
		{"SSE2", true, maskXORSSE2},
		{"AVX2", hasAVX2, maskXORAVX2},
		{"AVX512", hasAVX512, maskXORAVX512},
	}

	for _, k := range kernels {
		if !k.enabled {
			continue
		}
		t.Run(k.name, func(t *testing.T) {
			for n := 1; n <= 300; n++ {
				for off := 0; off < 4; off++ {
					src := raw[off : off+n]
					want := make([]byte, n)
					refMask(want, src, mask, off)

					key := rotatedMaskKey(mask, off)

					// Copy mode
					dst := make([]byte, n)
					k.fn(&dst[0], &src[0], n, key)
					if !bytes.Equal(dst, want) {
						t.Fatalf("%s copy mismatch n=%d off=%d", k.name, n, off)
					}

					// In-place mode
					inPlace := append([]byte(nil), src...)
					k.fn(&inPlace[0], &inPlace[0], n, key)
					if !bytes.Equal(inPlace, want) {
						t.Fatalf("%s in-place mismatch n=%d off=%d", k.name, n, off)
					}
				}
			}
		})
	}
}
