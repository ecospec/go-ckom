// TestGoldenAndCompressorReuse includes fixture data from ClickHouse/ch-go
// at d9ee203084e4e630b10e8fc2af1a6203e7be69ab (Apache-2.0).
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package lz4block

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

func TestRoundTripAndGolden(t *testing.T) {
	var c Compressor
	rng := rand.New(rand.NewPCG(3, 17))
	random := make([]byte, 1<<18)
	for i := range random {
		random[i] = byte(rng.Uint32())
	}
	mixed := bytes.Clone(random)
	for i := 1024; i < len(mixed); i += 4096 {
		copy(mixed[i:i+1024], mixed[i-1024:i])
	}
	cases := map[string][]byte{
		"empty": nil, "tiny-1": random[:1], "tiny-15": random[:15],
		"repetitive": bytes.Repeat([]byte("Hello!\n"), 50000),
		"mixed":      mixed, "windows": bytes.Repeat(random[:63<<10], 3), "random": random,
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			bound := CompressBlockBound(len(data))
			dst := make([]byte, bound)
			n, err := c.CompressBlock(data, dst)
			if err != nil || n <= 0 || n > bound {
				t.Fatalf("compressed %d (bound %d), err %v", n, bound, err)
			}
			out := make([]byte, len(data))
			got, err := UncompressBlock(dst[:n], out)
			if err != nil || got != len(data) || !bytes.Equal(out, data) {
				t.Fatalf("decoded %d, want %d, err %v", got, len(data), err)
			}
		})
	}
	if n, err := c.CompressBlock(random, make([]byte, len(random))); n != 0 || err != nil {
		t.Fatalf("incompressible short dst = %d, %v", n, err)
	}
	if CompressBlockBound(-1) != -1 || CompressBlockBound(math.MaxInt) != -1 || CompressBlockBound(0) != 16 {
		t.Fatal("invalid compression bound")
	}

	// ClickHouse/ch-go compress/_golden/data_compressed_lz4.raw bytes 25..53
	const golden = "7f48656c6c6f210a070082009300009a00b06c6f210a48656c6c6f210a"
	src := bytes.Repeat([]byte("Hello!\n"), 25)
	dst := make([]byte, CompressBlockBound(len(src)))
	n, err := CompressBlock(src, dst)
	if err != nil || hex.EncodeToString(dst[:n]) != golden {
		t.Fatalf("golden = %x (%v), want %s", dst[:n], err, golden)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if got, err := c.CompressBlock(src, dst); got != n || err != nil {
			t.Fatalf("reused = %d, %v", got, err)
		}
	}); allocs != 0 {
		t.Fatalf("reused compressor allocated %g times", allocs)
	}
}

func appendExt(dst []byte, n int) []byte {
	for n >= 255 {
		dst = append(dst, 255)
		n -= 255
	}
	return append(dst, byte(n))
}

func TestOverlappingMatchesAndMalformed(t *testing.T) {
	const guardByte = 0xe7
	checkGuard := func(encoded, want []byte) {
		t.Helper()
		buf := bytes.Repeat([]byte{guardByte}, len(want)+32)
		for _, sz := range []int{len(want), len(buf)} {
			n, err := UncompressBlock(encoded, buf[:sz])
			if err != nil || n != len(want) || !bytes.Equal(buf[:n], want) {
				t.Fatalf("decoded %d want %d err %v", n, len(want), err)
			}
			for _, b := range buf[n:] {
				if b != guardByte {
					t.Fatal("overwrote beyond decoded output")
				}
			}
		}
	}
	for _, offset := range []int{1, 2, 3, 4, 7, 8, 16, 17, 65535} {
		for _, match := range []int{4, 8, 16, 33, 304} {
			lit := make([]byte, offset)
			for i := range lit {
				lit[i] = byte(i*179 + 113)
			}
			b := []byte{byte(min(offset, 15)<<4 | min(match-4, 15))}
			if offset >= 15 {
				b = appendExt(b, offset-15)
			}
			b = append(b, lit...)
			b = binary.LittleEndian.AppendUint16(b, uint16(offset))
			if match >= 19 {
				b = appendExt(b, match-19)
			}
			want := bytes.Clone(lit)
			for range match {
				want = append(want, want[len(want)-offset])
			}
			checkGuard(b, want)
			checkGuard(append(b, 0x50, 'a', 'b', 'c', 'd', 'e'), append(want, "abcde"...))
		}
	}

	for _, tc := range []struct {
		name string
		src  []byte
		size int
	}{
		{"zero offset", []byte{0x10, 'a', 0, 0}, 16},
		{"oob offset", []byte{0x10, 'a', 2, 0}, 16},
		{"short lit", []byte{0x20, 'a'}, 16},
		{"short off", []byte{0x10, 'a', 1}, 16},
		{"trunc lit ext", []byte{0xf0, 0xff}, 1024},
		{"trunc match ext", []byte{0x1f, 'a', 1, 0, 0xff}, 1024},
		{"short dst lit", []byte{0x20, 'a', 'b'}, 1},
		{"short dst match", []byte{0x1f, 'a', 1, 0, 100}, 25},
		{"nonzero trailing match", []byte{0x11, 'a'}, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := bytes.Repeat([]byte{0xa5}, tc.size+16)
			n, err := UncompressBlock(tc.src, guard[:tc.size])
			if n != 0 || !errors.Is(err, ErrInvalidSourceShortBuffer) {
				t.Fatalf("%s: got %d, %v", tc.name, n, err)
			}
			if !bytes.Equal(guard[tc.size:], bytes.Repeat([]byte{0xa5}, 16)) {
				t.Fatal("overwrote guard")
			}
		})
	}
	if _, used := extendLength([]byte{255, 1}, math.MaxInt-255, math.MaxInt); used != 0 {
		t.Fatal("accepted overflowing extension")
	}
	var c Compressor
	data := bytes.Repeat([]byte("Hello!\n"), 35)
	dst := make([]byte, CompressBlockBound(len(data)))
	for _, sz := range []int{0, 1, 5, 15, len(dst) - 1, len(dst)} {
		n, err := c.CompressBlock(data, dst[:sz])
		if err != nil && !errors.Is(err, ErrInvalidSourceShortBuffer) {
			t.Fatalf("size %d: %v", sz, err)
		}
		if err == nil && n > 0 {
			want := make([]byte, len(data))
			if got, err := UncompressBlock(dst[:n], want); err != nil || got != len(data) || !bytes.Equal(want, data) {
				t.Fatalf("size %d decode: %d %v", sz, got, err)
			}
		}
	}
	_ = fmt.Sprint(c)
}
