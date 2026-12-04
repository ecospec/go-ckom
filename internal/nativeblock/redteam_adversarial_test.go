package nativeblock

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chframe"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

func appendUVarint(dst []byte, v uint64) []byte {
	return binary.AppendUvarint(dst, v)
}

func appendUInt64LE(dst []byte, v uint64) []byte {
	return binary.LittleEndian.AppendUint64(dst, v)
}

func appendUInt32LE(dst []byte, v uint32) []byte {
	return binary.LittleEndian.AppendUint32(dst, v)
}

func appendWireStr(dst []byte, s string) []byte {
	dst = appendUVarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func appendTCPBlockHeader(dst []byte, cols, rows uint64) []byte {
	// BlockInfo: field 0 (end) uses default BucketNum=-1, Overflows=false.
	dst = append(dst, 0)
	dst = appendUVarint(dst, cols)
	dst = appendUVarint(dst, rows)
	return dst
}

func appendTCPColMeta(dst []byte, name, typ string) []byte {
	dst = appendWireStr(dst, name)
	dst = appendWireStr(dst, typ)
	return append(dst, 0) // custom serialization = false
}

func TestRedTeamNativeBlockOOMBombsAndLimits(t *testing.T) {
	uvarMax := appendUVarint(nil, math.MaxUint64)

	t.Run("max_uint64_columns_and_rows_rejected_without_oom", func(t *testing.T) {
		payloads := []struct {
			name string
			rev  int
			raw  []byte
		}{
			{"http_max_cols", RevisionHTTP, append(append([]byte(nil), uvarMax...), 1)},
			{"http_max_rows", RevisionHTTP, append([]byte{1}, uvarMax...)},
			{"http_cols_over_limit", RevisionHTTP, append(appendUVarint(nil, maxColumns+1), 1)},
			{"http_rows_over_limit", RevisionHTTP, append([]byte{1}, appendUVarint(nil, maxRows+1)...)},
			{"tcp_max_cols", RevisionTCP, append([]byte{0}, append(append([]byte(nil), uvarMax...), 1)...)},
			{"tcp_max_rows", RevisionTCP, append([]byte{0, 1}, uvarMax...)},
		}
		for _, tc := range payloads {
			t.Run(tc.name, func(t *testing.T) {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)

				var blk Block
				err := blk.DecodeFrom(bytes.NewReader(tc.raw), tc.rev)

				runtime.ReadMemStats(&after)
				if !errors.Is(err, wire.ErrSizeLimitExceeded) {
					t.Fatalf("DecodeFrom(%s) err = %v, want wire.ErrSizeLimitExceeded", tc.name, err)
				}
				if delta := after.TotalAlloc - before.TotalAlloc; delta > 1<<20 {
					t.Fatalf("allocated %d bytes rejecting %s OOM bomb", delta, tc.name)
				}
			})
		}
	})

	t.Run("huge_rows_short_body_fixedstring_no_prealloc_oom", func(t *testing.T) {
		// 1<<24 rows * FixedString(1<<20) would be ~16 TiB; truncated body must fail with minimal alloc.
		raw := appendTCPBlockHeader(nil, 1, maxRows)
		raw = appendTCPColMeta(raw, "fs", "FixedString(1048576)")
		raw = append(raw, 1, 2, 3, 4) // short body

		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		var blk Block
		err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP)

		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatal("truncated FixedString(1MiB) x maxRows block unexpectedly succeeded")
		}
		if delta := after.TotalAlloc - before.TotalAlloc; delta > 4<<20 {
			t.Fatalf("pre-allocated %d bytes on truncated huge FixedString block", delta)
		}
	})

	t.Run("oversized_fixedstring_and_qbit_column_rejected", func(t *testing.T) {
		for _, typ := range []string{
			"FixedString(1000000000)",
			"QBit(Float32, 1000000000)",
		} {
			if _, err := InferColumn(typ); err == nil {
				t.Errorf("InferColumn(%q) succeeded, want dimension limit error", typ)
			}
			raw := appendTCPBlockHeader(nil, 1, 1)
			raw = appendTCPColMeta(raw, "c", typ)
			var blk Block
			if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
				t.Errorf("Block.DecodeFrom accepted %q", typ)
			}
		}
	})

	t.Run("excessive_nesting_bomb_in_type_and_dynamic_state", func(t *testing.T) {
		deepType := strings.Repeat("Array(", chtype.MaxNestingDepth+10) + "Int32" + strings.Repeat(")", chtype.MaxNestingDepth+10)
		if _, err := InferColumn(deepType); err == nil {
			t.Fatal("InferColumn accepted type exceeding MaxNestingDepth")
		}

		// Handcrafted Dynamic state recursively embedding Dynamic > MaxNestingDepth times.
		var raw []byte
		raw = appendTCPBlockHeader(raw, 1, 1)
		raw = appendTCPColMeta(raw, "dyn", "Dynamic")
		for range chtype.MaxNestingDepth + 5 {
			raw = appendUInt64LE(raw, DynamicFlattened) // mode
			raw = appendUVarint(raw, 1)                 // 1 member type
			raw = appendWireStr(raw, "Dynamic")         // recursive Dynamic!
		}

		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
			t.Fatal("recursive Dynamic wire state exceeding MaxNestingDepth unexpectedly succeeded")
		}
	})
}

func TestRedTeamNativeBlockRowMismatchTruncationsAndVarints(t *testing.T) {
	t.Run("new_block_column_row_count_mismatch", func(t *testing.T) {
		c1, err := InferColumn("Int32")
		if err != nil {
			t.Fatal(err)
		}
		c2, err := InferColumn("Int32")
		if err != nil {
			t.Fatal(err)
		}
		if err := c1.AppendAny(int32(1)); err != nil {
			t.Fatal(err)
		}
		if err := c1.AppendAny(int32(2)); err != nil {
			t.Fatal(err)
		}
		if err := c2.AppendAny(int32(1)); err != nil {
			t.Fatal(err)
		}
		if _, err := NewBlock(
			NamedColumn{Name: "a", Column: c1},
			NamedColumn{Name: "b", Column: c2},
		); err == nil {
			t.Fatal("NewBlock succeeded with mismatched column row counts (2 vs 1)")
		}
	})

	t.Run("wire_row_count_mismatch_truncated_second_column", func(t *testing.T) {
		raw := appendTCPBlockHeader(nil, 2, 2)
		raw = appendTCPColMeta(raw, "a", "UInt32")
		raw = appendUInt32LE(raw, 10)
		raw = appendUInt32LE(raw, 20)
		raw = appendTCPColMeta(raw, "b", "UInt32")
		raw = appendUInt32LE(raw, 30) // missing 2nd row!

		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
			t.Fatal("DecodeFrom succeeded despite second column having fewer rows than block")
		}
		if len(blk.Columns) != 0 || blk.Rows != 0 {
			t.Fatalf("DecodeFrom mutated receiver on error: Rows=%d Cols=%d", blk.Rows, len(blk.Columns))
		}
	})

	t.Run("truncated_and_overflowing_varints", func(t *testing.T) {
		bad := [][]byte{
			{0},                   // EOF after BlockInfo end
			{0, 0x80},             // incomplete varint col count
			{0, 0x80, 0x80, 0x80}, // multi-byte incomplete varint
			append([]byte{0}, bytes.Repeat([]byte{0x80}, 11)...), // >64-bit varint continuation bomb
			append([]byte{0}, bytes.Repeat([]byte{0xff}, 10)...), // max 10-byte continuation
			{1, 0, 99}, // invalid BlockInfo tag 99
			{1, 0, 1},  // duplicate BlockInfo tag 1
		}
		for i, raw := range bad {
			var blk Block
			if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
				t.Errorf("case %d (%x) unexpectedly decoded", i, raw)
			}
		}
	})

	t.Run("every_byte_truncation_of_complex_block_rejected", func(t *testing.T) {
		colStr, err := InferColumn("LowCardinality(String)")
		if err != nil {
			t.Fatal(err)
		}
		if err := colStr.AppendAny("alpha"); err != nil {
			t.Fatal(err)
		}
		colDyn, err := InferColumn("Dynamic")
		if err != nil {
			t.Fatal(err)
		}
		dynVal, err := cktype.NewDynamic("Int64", int64(42))
		if err != nil {
			t.Fatal(err)
		}
		if err := colDyn.AppendAny(dynVal); err != nil {
			t.Fatal(err)
		}
		blk, err := NewBlock(
			NamedColumn{Name: "lc", Column: colStr},
			NamedColumn{Name: "dyn", Column: colDyn},
		)
		if err != nil {
			t.Fatal(err)
		}
		var wireBuf bytes.Buffer
		if err := blk.EncodeTo(&wireBuf, RevisionTCP); err != nil {
			t.Fatal(err)
		}
		full := wireBuf.Bytes()
		for n := range len(full) {
			var got Block
			if err := got.DecodeFrom(bytes.NewReader(full[:n]), RevisionTCP); err == nil {
				t.Fatalf("truncated complex block at %d/%d bytes succeeded", n, len(full))
			}
		}
	})
}

func TestRedTeamNativeBlockStatePrefixLowCardinalityVariantDynamicJSON(t *testing.T) {
	t.Run("lowcardinality_bad_state_prefix_and_flags", func(t *testing.T) {
		cases := []struct {
			name      string
			stateMode uint64
			flags     uint64
		}{
			{"invalid_state_mode_2", 2, lcAdditional | lcUpdate | 0},
			{"missing_additional_bit", 1, lcUpdate | 0},
			{"unknown_flag_bits", 1, lcAdditional | lcUpdate | (1 << 20)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := appendTCPBlockHeader(nil, 1, 1)
				raw = appendTCPColMeta(raw, "lc", "LowCardinality(String)")
				raw = appendUInt64LE(raw, tc.stateMode)
				raw = appendUInt64LE(raw, tc.flags)
				raw = appendUInt64LE(raw, 1)     // dict size
				raw = appendWireStr(raw, "only") // dict[0]
				raw = appendUInt64LE(raw, 1)     // keys count
				raw = append(raw, 0)             // index 0

				var blk Block
				if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
					t.Fatalf("LowCardinality %s unexpectedly decoded", tc.name)
				}
			})
		}
	})

	t.Run("lowcardinality_oob_dictionary_index_999999_no_panic", func(t *testing.T) {
		// Dictionary has 1 item; 4-byte index encodes dict[999999] -> MUST return error, never panic.
		for _, lcType := range []string{"LowCardinality(String)", "LowCardinality(Nullable(String))"} {
			t.Run(lcType, func(t *testing.T) {
				raw := appendTCPBlockHeader(nil, 1, 1)
				raw = appendTCPColMeta(raw, "lc", lcType)
				raw = appendUInt64LE(raw, 1)                       // LowCardinality state prefix mode=1
				raw = appendUInt64LE(raw, lcAdditional|lcUpdate|2) // width=2 => UInt32 indices
				raw = appendUInt64LE(raw, 1)                       // dict entries = 1
				if strings.Contains(lcType, "Nullable") {
					raw = append(raw, 0) // null bitmap for 1 dict entry (not null)
				}
				raw = appendWireStr(raw, "only")
				raw = appendUInt64LE(raw, 1)      // key count = 1
				raw = appendUInt32LE(raw, 999999) // OOB dict[999999]!

				var blk Block
				if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
					t.Fatalf("%s accepted out-of-bounds dict[999999] without error", lcType)
				}
			})
		}

		// Empty dictionary (n = 0) with rows = 1 must also fail.
		rawEmpty := appendTCPBlockHeader(nil, 1, 1)
		rawEmpty = appendTCPColMeta(rawEmpty, "lc", "LowCardinality(String)")
		rawEmpty = appendUInt64LE(rawEmpty, 1)
		rawEmpty = appendUInt64LE(rawEmpty, lcAdditional|lcUpdate|0)
		rawEmpty = appendUInt64LE(rawEmpty, 0) // empty dict
		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(rawEmpty), RevisionTCP); err == nil {
			t.Fatal("LowCardinality with empty dictionary on non-empty block succeeded")
		}
	})

	t.Run("variant_bad_state_and_bad_discriminator", func(t *testing.T) {
		// Variant state mode != 0
		badState := appendTCPBlockHeader(nil, 1, 1)
		badState = appendTCPColMeta(badState, "v", "Variant(Int32, String)")
		badState = appendUInt64LE(badState, 9) // bad mode
		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(badState), RevisionTCP); err == nil {
			t.Fatal("Variant bad state mode=9 succeeded")
		}

		// Variant(Int32, String) has 2 members (0, 1) plus 255=NULL; discriminator 2 is OOB.
		badDisc := appendTCPBlockHeader(nil, 1, 1)
		badDisc = appendTCPColMeta(badDisc, "v", "Variant(Int32, String)")
		badDisc = appendUInt64LE(badDisc, 0) // Variant state mode=0
		badDisc = append(badDisc, 2)         // OOB discriminator!
		if err := blk.DecodeFrom(bytes.NewReader(badDisc), RevisionTCP); err == nil {
			t.Fatal("Variant bad discriminator=2 succeeded")
		}
	})

	t.Run("dynamic_bad_mode_duplicate_disallowed_type_and_bad_discriminator", func(t *testing.T) {
		// 1. Bad Dynamic mode=99
		badMode := appendTCPBlockHeader(nil, 1, 1)
		badMode = appendTCPColMeta(badMode, "d", "Dynamic")
		badMode = appendUInt64LE(badMode, 99)
		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(badMode), RevisionTCP); err == nil {
			t.Fatal("Dynamic mode=99 succeeded")
		}

		// 2. Duplicate member type ("Int32", "Int32")
		dupType := appendTCPBlockHeader(nil, 1, 1)
		dupType = appendTCPColMeta(dupType, "d", "Dynamic")
		dupType = appendUInt64LE(dupType, DynamicFlattened)
		dupType = appendUVarint(dupType, 2)
		dupType = appendWireStr(dupType, "Int32")
		dupType = appendWireStr(dupType, "Int32")
		if err := blk.DecodeFrom(bytes.NewReader(dupType), RevisionTCP); err == nil {
			t.Fatal("Dynamic duplicate member type succeeded")
		}

		// 3. Forbidden member type ("Nothing")
		badMember := appendTCPBlockHeader(nil, 1, 1)
		badMember = appendTCPColMeta(badMember, "d", "Dynamic")
		badMember = appendUInt64LE(badMember, DynamicFlattened)
		badMember = appendUVarint(badMember, 1)
		badMember = appendWireStr(badMember, "Nothing")
		if err := blk.DecodeFrom(bytes.NewReader(badMember), RevisionTCP); err == nil {
			t.Fatal("Dynamic Nothing member type succeeded")
		}

		// 4. Out-of-range discriminator (1 member -> valid disc is 0 or 255; pass 5)
		badDisc := appendTCPBlockHeader(nil, 1, 1)
		badDisc = appendTCPColMeta(badDisc, "d", "Dynamic")
		badDisc = appendUInt64LE(badDisc, DynamicFlattened)
		badDisc = appendUVarint(badDisc, 1)
		badDisc = appendWireStr(badDisc, "Int32")
		badDisc = append(badDisc, 5) // OOB discriminator!
		if err := blk.DecodeFrom(bytes.NewReader(badDisc), RevisionTCP); err == nil {
			t.Fatal("Dynamic OOB discriminator=5 succeeded")
		}

		// 5. DynamicLegacy invalid wireMax >= 255
		badLegacyMax := appendTCPBlockHeader(nil, 1, 1)
		badLegacyMax = appendTCPColMeta(badLegacyMax, "d", "Dynamic")
		badLegacyMax = appendUInt64LE(badLegacyMax, DynamicLegacy)
		badLegacyMax = appendUVarint(badLegacyMax, 255)
		if err := blk.DecodeFrom(bytes.NewReader(badLegacyMax), RevisionTCP); err == nil {
			t.Fatal("DynamicLegacy wireMax=255 succeeded")
		}
	})

	t.Run("json_bad_mode_duplicate_paths_and_wireMaxPaths", func(t *testing.T) {
		badMode := appendTCPBlockHeader(nil, 1, 1)
		badMode = appendTCPColMeta(badMode, "j", "JSON")
		badMode = appendUInt64LE(badMode, 9) // invalid JSON mode
		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(badMode), RevisionTCP); err == nil {
			t.Fatal("JSON mode=9 succeeded")
		}

		dupPath := appendTCPBlockHeader(nil, 1, 1)
		dupPath = appendTCPColMeta(dupPath, "j", "JSON")
		dupPath = appendUInt64LE(dupPath, JSONFlattened)
		dupPath = appendUVarint(dupPath, 2)
		dupPath = appendWireStr(dupPath, "a.b")
		dupPath = appendWireStr(dupPath, "a.b")
		if err := blk.DecodeFrom(bytes.NewReader(dupPath), RevisionTCP); err == nil {
			t.Fatal("JSON duplicate dynamic path succeeded")
		}

		overLegacyMax := appendTCPBlockHeader(nil, 1, 1)
		overLegacyMax = appendTCPColMeta(overLegacyMax, "j", "JSON")
		overLegacyMax = appendUInt64LE(overLegacyMax, JSONLegacy)
		overLegacyMax = appendUVarint(overLegacyMax, 1) // wireMaxPaths = 1
		overLegacyMax = appendUVarint(overLegacyMax, 2) // 2 paths > wireMaxPaths!
		if err := blk.DecodeFrom(bytes.NewReader(overLegacyMax), RevisionTCP); err == nil {
			t.Fatal("JSONLegacy path count > wireMaxPaths succeeded")
		}
	})

	t.Run("array_decreasing_offsets_rejected", func(t *testing.T) {
		raw := appendTCPBlockHeader(nil, 1, 2)
		raw = appendTCPColMeta(raw, "arr", "Array(Int32)")
		raw = appendUInt64LE(raw, 5) // row 0 end = 5
		raw = appendUInt64LE(raw, 2) // row 1 end = 2 < 5 (decreasing!)
		for range 2 {
			raw = appendUInt32LE(raw, 1)
		}
		var blk Block
		if err := blk.DecodeFrom(bytes.NewReader(raw), RevisionTCP); err == nil {
			t.Fatal("Array with decreasing offsets [5, 2] succeeded")
		}
	})
}

func FuzzNativeBlockDecode(f *testing.F) {
	col, err := InferColumn("Tuple(id UInt64, name LowCardinality(String), tags Array(Nullable(String)), d Dynamic, j JSON)")
	if err != nil {
		f.Fatal(err)
	}
	blk, err := NewBlock(NamedColumn{Name: "rec", Column: col})
	if err != nil {
		f.Fatal(err)
	}
	var tcpBuf, httpBuf bytes.Buffer
	_ = blk.EncodeTo(&tcpBuf, RevisionTCP)
	_ = blk.EncodeTo(&httpBuf, RevisionHTTP)

	f.Add(tcpBuf.Bytes(), true)
	f.Add(httpBuf.Bytes(), false)
	f.Add(appendTCPBlockHeader(nil, 1, 1), true)

	f.Fuzz(func(t *testing.T, data []byte, useTCP bool) {
		rev := RevisionHTTP
		if useTCP {
			rev = RevisionTCP
		}
		var b Block
		_ = b.DecodeFrom(bytes.NewReader(data), rev)

		var cb Block
		_ = cb.DecodeCompressed(
			bytes.NewReader(data),
			rev,
			chframe.WithMaxCompressedSize(64<<10),
			chframe.WithMaxUncompressedSize(64<<10),
		)
	})
}
