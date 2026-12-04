package chframe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"runtime"
	"testing"
)

func TestRedTeamDecompressionBombsAndIntegerOverflow(t *testing.T) {
	t.Run("2GiB_header_bomb_rejected_before_allocation", func(t *testing.T) {
		tinyLZ4 := []byte{0x10, 'A'} // 1 literal 'A'
		bomb := makeFrame(MethodLZ4, tinyLZ4, 2<<30)

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		fr := NewFrameReader(bytes.NewReader(bomb))
		_, err := fr.ReadFrame()

		runtime.ReadMemStats(&after)
		if !errors.Is(err, ErrSizeLimitExceeded) {
			t.Fatalf("2 GiB frame bomb error = %v, want ErrSizeLimitExceeded", err)
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 1<<20 {
			t.Fatalf("allocated %d bytes rejecting 2 GiB bomb; expected pre-alloc rejection", delta)
		}
	})

	t.Run("max_uint32_size_and_overflow_headers", func(t *testing.T) {
		cases := []struct {
			name string
			comp uint32
			raw  uint32
		}{
			{"comp_zero", 0, 16},
			{"comp_under_subheader", SubHeaderSize - 1, 16},
			{"comp_max_uint32", math.MaxUint32, 16},
			{"raw_max_uint32", SubHeaderSize + 2, math.MaxUint32},
			{"both_max_uint32", math.MaxUint32, math.MaxUint32},
			{"raw_zero_nonempty_comp", SubHeaderSize + 4, 0},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hdr := make([]byte, HeaderSize)
				hdr[16] = byte(MethodLZ4)
				binary.LittleEndian.PutUint32(hdr[17:21], tc.comp)
				binary.LittleEndian.PutUint32(hdr[21:25], tc.raw)
				fr := NewFrameReader(bytes.NewReader(hdr))
				if _, err := fr.ReadFrame(); err == nil {
					t.Fatalf("expected error for hostile header %+v", tc)
				}
			})
		}
	})

	t.Run("128MiB_max_limit_valid_checksum_tiny_payload_prealloc_bomb", func(t *testing.T) {
		// Even with valid CityHash128 and uncompressed == DefaultMaxUncompressedSize (128 MiB),
		// a 2-byte LZ4 payload can never decompress to 128 MiB (max LZ4 ratio ~255:1).
		// Rejecting or sizing progressively avoids 128 MiB per-frame heap spikes.
		tinyLZ4 := []byte{0x10, 'A'}
		bomb := makeFrame(MethodLZ4, tinyLZ4, DefaultMaxUncompressedSize)

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		fr := NewFrameReader(bytes.NewReader(bomb))
		_, err := fr.ReadFrame()

		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatal("tiny 2-byte LZ4 payload claiming 128 MiB unexpectedly succeeded")
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta >= 32<<20 {
			t.Fatalf("pre-allocated %d bytes (>=32 MiB) for a 2-byte LZ4 payload before verifying decompression ratio/decode", delta)
		}
	})
}

func TestRedTeamTruncatedAndSingleBitChecksumCorruptions(t *testing.T) {
	sample := bytes.Repeat([]byte("ABCD0123456789!"), 12)
	var lz4Buf bytes.Buffer
	fw := NewFrameWriter(MethodLZ4, WithWriter(&lz4Buf))
	if _, err := fw.Write(sample); err != nil {
		t.Fatalf("FrameWriter.Write: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("FrameWriter.Close: %v", err)
	}
	lz4Frame := lz4Buf.Bytes()
	noneFrame := makeFrame(MethodNone, sample, uint32(len(sample)))

	t.Run("every_truncation_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			frame []byte
		}{
			{"none", noneFrame},
			{"lz4", lz4Frame},
		} {
			for n := 1; n < len(tc.frame); n++ {
				fr := NewFrameReader(bytes.NewReader(tc.frame[:n]))
				if _, err := fr.ReadFrame(); err == nil {
					t.Fatalf("%s truncated frame at %d/%d bytes succeeded", tc.name, n, len(tc.frame))
				}
			}
		}
		// Empty stream returns EOF cleanly.
		fr := NewFrameReader(bytes.NewReader(nil))
		if _, err := fr.ReadFrame(); !errors.Is(err, io.EOF) {
			t.Fatalf("empty stream error = %v, want io.EOF", err)
		}
	})

	t.Run("every_single_bit_flip_detected", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			frame []byte
		}{
			{"none", noneFrame},
			{"lz4", lz4Frame},
		} {
			for byteIdx := range tc.frame {
				for bit := uint8(0); bit < 8; bit++ {
					corrupt := append([]byte(nil), tc.frame...)
					corrupt[byteIdx] ^= 1 << bit

					fr := NewFrameReader(bytes.NewReader(corrupt))
					if _, err := fr.ReadFrame(); err == nil {
						t.Fatalf("%s single-bit flip at byte=%d bit=%d went undetected", tc.name, byteIdx, bit)
					}
				}
			}
		}

		// Explicitly check checksum flip yields *CorruptedDataError.
		corrupt := append([]byte(nil), noneFrame...)
		corrupt[0] ^= 0x01
		fr := NewFrameReader(bytes.NewReader(corrupt))
		_, err := fr.ReadFrame()
		var cde *CorruptedDataError
		if !errors.As(err, &cde) {
			t.Fatalf("checksum bit flip error = %T (%v), want *CorruptedDataError", err, err)
		}
	})

	t.Run("unsupported_methods", func(t *testing.T) {
		for _, m := range []Method{Method(0x00), Method(0x01), Method(0xFF), MethodZSTD} {
			frame := makeFrame(m, []byte("abc"), 3)
			fr := NewFrameReader(bytes.NewReader(frame))
			_, err := fr.ReadFrame()
			if !errors.Is(err, ErrUnsupportedCompressionMethod) {
				t.Fatalf("method %#x error = %v, want ErrUnsupportedCompressionMethod", byte(m), err)
			}
		}
	})
}

func TestRedTeamLZ4OutOfBoundsMatchAndLengths(t *testing.T) {
	// All payloads get a valid CityHash128 via makeFrame so they reach lz4block.UncompressBlock.
	hostileLZ4 := []struct {
		name    string
		payload []byte
		outSize uint32
	}{
		{"empty_payload_nonzero_out", nil, 16},
		{"zero_match_offset", []byte{0x10, 'A', 0x00, 0x00}, 10},
		{"oob_match_offset_past_start", []byte{0x10, 'A', 0xFF, 0x00}, 10},
		{"literal_len_varint_truncated", []byte{0xF0, 0xFF, 0xFF}, 600},
		{"literal_len_exceeds_src", []byte{0x50, 'A', 'B'}, 5},
		{"literal_len_exceeds_dst", []byte{0x50, 'A', 'B', 'C', 'D', 'E'}, 3},
		{"match_len_varint_truncated", []byte{0x1F, 'A', 0x01, 0x00, 0xFF}, 300},
		{"match_extends_past_dst", []byte{0x1F, 'A', 0x01, 0x00, 0x10}, 10},
		{"output_size_short_vs_declared", []byte{0x30, 'A', 'B', 'C'}, 10},
		{"trailing_garbage_in_src", []byte{0x10, 'A', 0x99}, 1},
		{"integer_overflow_literal_len_varint", append([]byte{0xF0}, bytes.Repeat([]byte{0xFF}, 32)...), 64},
	}

	for _, tc := range hostileLZ4 {
		t.Run(tc.name, func(t *testing.T) {
			frame := makeFrame(MethodLZ4, tc.payload, tc.outSize)
			fr := NewFrameReader(bytes.NewReader(frame))
			if out, err := fr.ReadFrame(); err == nil {
				t.Fatalf("hostile LZ4 %s unexpectedly succeeded with len=%d", tc.name, len(out))
			}
		})
	}
}

func FuzzFrameDecode(f *testing.F) {
	valid := makeFrame(MethodNone, []byte("hello clickhouse"), 16)
	f.Add(valid, uint32(16), true)
	f.Add([]byte{0x10, 'A'}, uint32(1), false)
	f.Add([]byte{0x1F, 'A', 0x01, 0x00, 0x00}, uint32(20), false)

	f.Fuzz(func(t *testing.T, data []byte, outSize uint32, rawWire bool) {
		const capLimit = 64 << 10
		if rawWire {
			fr := NewFrameReader(
				bytes.NewReader(data),
				WithMaxCompressedSize(capLimit),
				WithMaxUncompressedSize(capLimit),
			)
			_, _ = fr.ReadFrame()

			sr := NewFrameReader(
				bytes.NewReader(data),
				WithMaxCompressedSize(capLimit),
				WithMaxUncompressedSize(capLimit),
			)
			buf := make([]byte, 256)
			for range 8 {
				if _, err := sr.Read(buf); err != nil {
					break
				}
			}
			return
		}

		// Craft valid checksum around arbitrary LZ4 bytes to reach lz4block.UncompressBlock directly.
		clampedOut := outSize % capLimit
		if len(data) > capLimit {
			data = data[:capLimit]
		}
		frame := makeFrame(MethodLZ4, data, clampedOut)
		fr := NewFrameReader(
			bytes.NewReader(frame),
			WithMaxCompressedSize(capLimit+SubHeaderSize),
			WithMaxUncompressedSize(capLimit),
		)
		out, err := fr.ReadFrame()
		if err == nil && uint32(len(out)) != clampedOut {
			t.Fatalf("decoded len %d != declared %d", len(out), clampedOut)
		}
	})
}
