package wsev

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
)

func refMask(dst, src []byte, mask [4]byte, offset int) {
	for i := range src {
		dst[i] = src[i] ^ mask[(offset+i)&3]
	}
}

func TestMaskAllLengthsOffsetsAlignments(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	mask := [4]byte{0x13, 0x37, 0xde, 0xad}

	// Test every length 0..320 plus larger sizes across all offsets 0..7 and
	// unaligned slice starts 0..15, both in-place and copy modes.
	lengths := make([]int, 0, 330)
	for n := 0; n <= 320; n++ {
		lengths = append(lengths, n)
	}
	lengths = append(lengths, 511, 512, 513, 1024, 4096, 16384+13)

	raw := make([]byte, 16384+64)
	rng.Read(raw)

	for _, n := range lengths {
		for offset := 0; offset < 4; offset++ {
			align := n % 16
			src := raw[align : align+n]
			want := make([]byte, n)
			refMask(want, src, mask, offset)

			// 1. In-place via maskBytes
			inPlace := append([]byte(nil), src...)
			maskBytes(inPlace, mask, offset)
			if !bytes.Equal(inPlace, want) {
				t.Fatalf("maskBytes mismatch n=%d offset=%d align=%d", n, offset, align)
			}

			// 2. Copy via maskBytesCopy
			dst := make([]byte, n+align)
			out := dst[align : align+n]
			maskBytesCopy(out, src, mask, offset)
			if !bytes.Equal(out, want) {
				t.Fatalf("maskBytesCopy mismatch n=%d offset=%d align=%d", n, offset, align)
			}

			// 3. Generic fallback
			gen := make([]byte, n)
			maskXORGeneric(gen, src, rotatedMaskKey(mask, offset))
			if !bytes.Equal(gen, want) {
				t.Fatalf("maskXORGeneric mismatch n=%d offset=%d", n, offset)
			}
		}
	}
}

func TestMaskChunkedStreamingMatchesWhole(t *testing.T) {
	rng := rand.New(rand.NewSource(99))
	mask := [4]byte{0xaa, 0x55, 0x0f, 0xf0}

	full := make([]byte, 4096)
	rng.Read(full)

	want := make([]byte, len(full))
	refMask(want, full, mask, 0)

	// Unmask in odd chunk sizes using maskBytesCopy with running offset.
	chunked := make([]byte, len(full))
	chunks := []int{1, 2, 3, 5, 7, 13, 16, 31, 32, 63, 64, 127, 255, 257, 513}
	pos := 0
	for i := 0; pos < len(full); i++ {
		sz := chunks[i%len(chunks)]
		if pos+sz > len(full) {
			sz = len(full) - pos
		}
		maskBytesCopy(chunked[pos:pos+sz], full[pos:pos+sz], mask, pos)
		pos += sz
	}

	if !bytes.Equal(chunked, want) {
		t.Fatal("chunked maskBytesCopy mismatch")
	}
}

func TestIsValidUTF8(t *testing.T) {
	// Pure ASCII across many lengths
	for _, n := range []int{0, 1, 7, 8, 15, 16, 31, 32, 33, 63, 64, 127, 128, 129, 256, 4096} {
		b := bytes.Repeat([]byte("a"), n)
		if !isValidUTF8(b) {
			t.Fatalf("expected valid ASCII for n=%d", n)
		}
		if n > 0 {
			// Inject invalid UTF-8 byte at various positions
			for _, idx := range []int{0, n / 2, n - 1} {
				bad := append([]byte(nil), b...)
				bad[idx] = 0xff
				if isValidUTF8(bad) {
					t.Fatalf("expected invalid UTF-8 for n=%d idx=%d", n, idx)
				}
			}
		}
	}

	// Valid multi-byte UTF-8 mixed with long ASCII prefix/suffix
	valid := append(bytes.Repeat([]byte("x"), 200), []byte("héllo € 🚀 world")...)
	if !isValidUTF8(valid) {
		t.Fatal("expected valid UTF-8 with multibyte runes")
	}

	// Truncated multi-byte sequence after long ASCII prefix
	invalid := append(bytes.Repeat([]byte("x"), 200), 0xe2, 0x82)
	if isValidUTF8(invalid) {
		t.Fatal("expected invalid truncated UTF-8")
	}
}

func TestCodecHeaderRoundTripAndPartialReads(t *testing.T) {
	c := newCodec()
	cb, err := newCircbuf(DefaultBufferSize)
	RequireNil(t, err)

	cases := []header{
		{Fin: true, OpCode: opBinary, Masked: false, Length: 0},
		{Fin: true, OpCode: opText, Masked: true, Mask: [4]byte{1, 2, 3, 4}, Length: 125},
		{Fin: false, OpCode: opBinary, Masked: true, Mask: [4]byte{9, 8, 7, 6}, Length: 126},
		{Fin: true, OpCode: opBinary, Masked: false, Length: 65535},
		{Fin: true, OpCode: opBinary, Masked: true, Mask: [4]byte{0xff, 0x00, 0xaa, 0x55}, Length: 65536},
		{Fin: true, Rsv: 3, OpCode: opPing, Masked: true, Mask: [4]byte{5, 6, 7, 8}, Length: 42},
	}

	for _, tc := range cases {
		raw, err := c.BuildHeader(tc)
		RequireNil(t, err)

		// Feed 1 byte at a time to verify transactional ErrDataNeeded behavior.
		cb.reset()
		var got header
		for i := 0; i < len(raw)-1; i++ {
			RequireNil(t, cb.write(raw[i:i+1]))
			if err := c.ReadHeader(&got, cb); err != ErrDataNeeded {
				t.Fatalf("expected ErrDataNeeded at byte %d/%d, got %v", i+1, len(raw), err)
			}
			// Header must not be partially mutated on ErrDataNeeded.
			RequireEqual(t, header{}, got)
		}

		RequireNil(t, cb.write(raw[len(raw)-1:]))
		RequireNil(t, c.ReadHeader(&got, cb))
		RequireEqual(t, tc.Fin, got.Fin)
		RequireEqual(t, tc.Rsv, got.Rsv)
		RequireEqual(t, tc.OpCode, got.OpCode)
		RequireEqual(t, tc.Masked, got.Masked)
		RequireEqual(t, tc.Mask, got.Mask)
		RequireEqual(t, tc.Length, got.Length)
		RequireEqual(t, tc.Length, got.remaining)
		RequireEqual(t, 0, cb.buffered())
	}
}

func BenchmarkMask(b *testing.B) {
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	key := rotatedMaskKey(mask, 0)

	for _, size := range []int{64, 256, 1024, 4096, 16384, 65536} {
		src := make([]byte, size)
		dst := make([]byte, size)

		b.Run(fmt.Sprintf("SIMD_InPlace_%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			for i := 0; i < b.N; i++ {
				maskBytes(dst, mask, 0)
			}
		})
		b.Run(fmt.Sprintf("SIMD_Copy_%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			for i := 0; i < b.N; i++ {
				maskBytesCopy(dst, src, mask, 0)
			}
		})
		b.Run(fmt.Sprintf("Generic_InPlace_%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			for i := 0; i < b.N; i++ {
				maskXORGeneric(dst, dst, key)
			}
		})
	}
}

func BenchmarkIsValidUTF8(b *testing.B) {
	for _, size := range []int{64, 256, 1024, 4096, 16384} {
		data := bytes.Repeat([]byte("a"), size)
		b.Run(fmt.Sprintf("ASCII_%d", size), func(b *testing.B) {
			b.SetBytes(int64(size))
			for i := 0; i < b.N; i++ {
				if !isValidUTF8(data) {
					b.Fatal("unexpected")
				}
			}
		})
	}
}
