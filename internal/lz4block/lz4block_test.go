// TestGoldenAndCompressorReuse includes fixture data from ClickHouse/ch-go
// at d9ee203084e4e630b10e8fc2af1a6203e7be69ab.
// Fixture copyright 2016-2023 ClickHouse, Inc. Licensed under Apache-2.0.
// The payload from compress/_golden/data_compressed_lz4.raw is embedded as
// hexadecimal text. Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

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

func TestRoundTrip(t *testing.T) {
	var c Compressor
	rng := rand.New(rand.NewPCG(3, 17))
	random := make([]byte, 1<<20)
	for i := range random {
		random[i] = byte(rng.Uint32())
	}
	mixed := bytes.Clone(random)
	for i := 1024; i < len(mixed); i += 4096 {
		copy(mixed[i:i+1024], mixed[i-1024:i])
	}
	wide := bytes.Repeat(random[:63<<10], 5)
	cases := map[string][]byte{
		"empty": nil, "repetitive": bytes.Repeat([]byte("Hello!\n"), 150000),
		"mixed": mixed, "multiple windows": wide, "random": random,
	}
	for i := 1; i <= 15; i++ {
		cases[fmt.Sprintf("tiny-%d", i)] = random[:i]
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			bound := CompressBlockBound(len(data))
			dst := make([]byte, bound)
			n, err := c.CompressBlock(data, dst)
			if err != nil || n <= 0 || n > bound {
				t.Fatalf("compressed size %d, bound %d, error %v", n, bound, err)
			}
			out := make([]byte, len(data))
			got, err := UncompressBlock(dst[:n], out)
			if err != nil || got != len(data) || !bytes.Equal(out, data) {
				t.Fatalf("decoded size %d, want %d, error %v", got, len(data), err)
			}
			if len(data) == 0 && (n != 1 || dst[0] != 0) {
				t.Fatalf("empty input encoded as %x", dst[:n])
			}
		})
	}

	n, err := c.CompressBlock(random, make([]byte, len(random)))
	if n != 0 || err != nil {
		t.Fatalf("below-bound size %d, error %v", n, err)
	}
	dst := make([]byte, CompressBlockBound(len(random)))
	n, err = c.CompressBlock(random, dst)
	if err != nil || n != 1+((len(random)-15)/255)+1+len(random) ||
		dst[0] != 0xf0 || !bytes.Equal(dst[n-len(random):n], random) {
		t.Fatalf("expected literal-only block, got %d bytes, %v", n, err)
	}
	n, err = UncompressBlock(nil, dst)
	if err != nil || n != 0 {
		t.Fatalf("empty compressed block = %d, %v", n, err)
	}
	if CompressBlockBound(-1) != -1 || CompressBlockBound(math.MaxInt) != -1 ||
		CompressBlockBound(0) != 16 || CompressBlockBound(255) != 272 {
		t.Fatal("invalid compression bound")
	}
}

// Payload copied from ClickHouse/ch-go (Apache-2.0), revision
// d9ee203084e4e630b10e8fc2af1a6203e7be69ab, file
// compress/_golden/data_compressed_lz4.raw, bytes 25 through 53.
func TestGoldenAndCompressorReuse(t *testing.T) {
	const golden = "7f48656c6c6f210a070082009300009a00b06c6f210a48656c6c6f210a"
	src := bytes.Repeat([]byte("Hello!\n"), 25)
	dst := make([]byte, CompressBlockBound(len(src)))
	n, err := CompressBlock(src, dst)
	if err != nil || hex.EncodeToString(dst[:n]) != golden {
		t.Fatalf("compressed = %x, error %v, want %s", dst[:n], err, golden)
	}
	var c Compressor
	check := func() {
		c.Reset()
		got, err := c.CompressBlock(src, dst)
		if got != n || err != nil {
			t.Fatalf("reused compressor = %d, %v, want %d", got, err, n)
		}
	}
	if allocs := testing.AllocsPerRun(100, check); allocs != 0 {
		t.Fatalf("reused compressor allocated %g times", allocs)
	}
}

func TestCompressorDestinationBoundaries(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 31))
	prefix := make([]byte, 1100)
	for i := range prefix {
		prefix[i] = byte(rng.Uint32())
	}
	lateMatch := append(bytes.Clone(prefix[:300]), bytes.Repeat([]byte{0xfd}, 1000)...)
	sparseMatch := append(bytes.Clone(prefix[:300]), bytes.Repeat([]byte{0xfd}, 7)...)
	sparseMatch = append(sparseMatch, prefix[300:]...)
	for _, data := range [][]byte{
		bytes.Repeat([]byte("Hello!\n"), 35),
		lateMatch,
		sparseMatch,
		append(bytes.Repeat([]byte{0xfa}, 300), prefix...),
	} {
		want := make([]byte, len(data))
		dst := make([]byte, CompressBlockBound(len(data)))
		var c Compressor
		for size := range len(dst) + 1 {
			n, err := c.CompressBlock(data, dst[:size])
			if err != nil {
				if !errors.Is(err, ErrInvalidSourceShortBuffer) || n != 0 {
					t.Fatalf("buffer size %d: got %d, %v", size, n, err)
				}
				continue
			}
			if n > 0 {
				got, err := UncompressBlock(dst[:n], want)
				if err != nil || got != len(data) || !bytes.Equal(want, data) {
					t.Fatalf("buffer size %d: decode %d, %v", size, got, err)
				}
			}
		}
	}
}

func appendExtension(dst []byte, n int) []byte {
	for n >= 255 {
		dst = append(dst, 255)
		n -= 255
	}
	return append(dst, byte(n))
}

func TestOverlappingMatchesAndGuards(t *testing.T) {
	for _, offset := range []int{1, 2, 3, 4, 5, 7, 15, 16, 17, 65535} {
		for _, match := range []int{4, 8, 16, 19, 33, 304, 1021} {
			t.Run(fmt.Sprintf("%d/%d", offset, match), func(t *testing.T) {
				literal := make([]byte, offset)
				for i := range literal {
					literal[i] = byte(i*179 + 113)
				}
				b := []byte{byte(min(offset, 15)<<4 | min(match-4, 15))}
				if offset >= 15 {
					b = appendExtension(b, offset-15)
				}
				b = append(b, literal...)
				b = binary.LittleEndian.AppendUint16(b, uint16(offset))
				if match >= 19 {
					b = appendExtension(b, match-19)
				}
				want := bytes.Clone(literal)
				for range match {
					want = append(want, want[len(want)-offset])
				}
				// Test both a match at EOF (accepted by pierrec/lz4) and
				// a specification-conforming block with a final literal run.
				checkDecodeGuard(t, b, want)
				b = append(b, 0x50, 'a', 'b', 'c', 'd', 'e')
				checkDecodeGuard(t, b, append(want, "abcde"...))
			})
		}
	}
	// The fast literal copy is valid with exactly 16 bytes of source and destination.
	checkDecodeGuard(t, append([]byte{0xf0, 1}, []byte("0123456789abcdef")...), []byte("0123456789abcdef"))
	// A one-byte literal and many source bytes must still fit a short destination.
	checkDecodeGuard(t, []byte{0x1f, 'a', 1, 0, 0, 0x50, 'a', 'b', 'c', 'd', 'e'}, append(bytes.Repeat([]byte{'a'}, 20), "abcde"...))
}

func checkDecodeGuard(t *testing.T, encoded, want []byte) {
	t.Helper()
	const guardByte = 0xe7
	buf := bytes.Repeat([]byte{guardByte}, len(want)+32)
	for _, size := range []int{len(want), len(buf)} {
		n, err := UncompressBlock(encoded, buf[:size])
		if err != nil || n != len(want) || !bytes.Equal(buf[:n], want) {
			t.Fatalf("decoded size %d, want %d, error %v", n, len(want), err)
		}
		for _, b := range buf[n:] {
			if b != guardByte {
				t.Fatal("decoder overwrote the destination beyond its output")
			}
		}
	}
}

func TestMalformedBlocks(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  []byte
		size int
	}{
		{"zero offset", []byte{0x10, 'a', 0, 0}, 16},
		{"offset beyond output", []byte{0x10, 'a', 2, 0}, 16},
		{"truncated literal", []byte{0x20, 'a'}, 16},
		{"truncated offset", []byte{0x10, 'a', 1}, 16},
		{"truncated literal extension", []byte{0xf0}, 32},
		{"truncated multiple literal extensions", []byte{0xf0, 0xff, 0xff}, 1024},
		{"truncated match extension", []byte{0x1f, 'a', 1, 0}, 32},
		{"truncated multiple match extensions", []byte{0x1f, 'a', 1, 0, 0xff, 0xff}, 1024},
		{"short literal destination", []byte{0x20, 'a', 'b'}, 1},
		{"short literal shortcut destination", append([]byte{0xf0, 1}, make([]byte, 32)...), 15},
		{"short match destination", []byte{0x10, 'a', 1, 0, 0}, 4},
		{"short extended match destination", []byte{0x1f, 'a', 1, 0, 100}, 25},
		{"nonzero match nibble", []byte{0x11, 'a'}, 16},
		{"nonzero match nibble after match", []byte{0x10, 'a', 1, 0, 0x01}, 16},
		{"invalid offset after a valid match", []byte{0x10, 'a', 1, 0, 0, 6, 0}, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := bytes.Repeat([]byte{0xa5}, tc.size+32)
			n, err := UncompressBlock(tc.src, guard[:tc.size])
			if n != 0 || !errors.Is(err, ErrInvalidSourceShortBuffer) {
				t.Fatalf("size %d, error %v", n, err)
			}
			if !bytes.Equal(guard[tc.size:], bytes.Repeat([]byte{0xa5}, 32)) {
				t.Fatal("decoder wrote beyond the destination length")
			}
		})
	}
	if _, used := extendLength([]byte{255, 1}, math.MaxInt-255, math.MaxInt); used != 0 {
		t.Fatal("accepted overflowing extension")
	}
	if got, used := extendLength([]byte{254}, math.MaxInt-254, math.MaxInt); got != math.MaxInt || used != 1 {
		t.Fatalf("length up to MaxInt = %d, %d", got, used)
	}
}
