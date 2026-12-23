// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// proto/block.go:11-15,21-65,129-216,244-318. Added revision checks, bounded type
// inference, preflight validation and streaming frame integration.
// Full license: ../../LICENSES/ch-go-Apache-2.0.txt.

package nativeblock

import (
	"fmt"
	"io"
	"slices"

	"github.com/ecospec/go-ckom/internal/bufpool"
	"github.com/ecospec/go-ckom/internal/chframe"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/wire"
)

const (
	RevisionHTTP = 0
	RevisionTCP  = 54460
)

type BlockInfo struct {
	Overflows bool
	BucketNum int32
	// HasBucket distinguishes an explicit bucket zero from the zero value's -1.
	HasBucket bool
}

func (i BlockInfo) encode(w *wire.Writer) error {
	bucket := i.BucketNum
	if !i.HasBucket && bucket == 0 {
		bucket = -1
	}
	_ = w.WriteUVarInt(1)
	_ = w.WriteBool(i.Overflows)
	_ = w.WriteUVarInt(2)
	_ = w.WriteInt32(bucket)
	return w.WriteUVarInt(0)
}
func (i *BlockInfo) decode(r *wire.Reader) error {
	*i = BlockInfo{BucketNum: -1}
	var seen uint8
	for {
		tag, err := r.ReadUVarInt()
		if err != nil || tag == 0 {
			return err
		}
		if tag > 2 || seen&(1<<tag) != 0 {
			return fmt.Errorf("nativeblock: invalid BlockInfo tag %d", tag)
		}
		seen |= 1 << tag
		if tag == 1 {
			i.Overflows, err = r.ReadBool()
		} else {
			i.BucketNum, err = r.ReadInt32()
			i.HasBucket = i.BucketNum != -1
		}
		if err != nil {
			return err
		}
	}
}

type NamedColumn struct {
	Name   string
	Column Column
}
type Block struct {
	Info    BlockInfo
	Rows    int
	Columns []NamedColumn
}

func NewBlock(columns ...NamedColumn) (*Block, error) {
	b := &Block{Columns: slices.Clone(columns)}
	if len(columns) > 0 {
		if err := validateColumnTree(columns[0].Column, 0); err != nil {
			return nil, err
		}
		b.Rows = columns[0].Column.Rows()
	}
	return b, b.Validate()
}

func checkRevision(revision int) error {
	if revision != RevisionTCP && revision != RevisionHTTP {
		return fmt.Errorf("nativeblock: unsupported revision %d", revision)
	}
	return nil
}

func columnChildren(c Column, visit func(Column) error) error {
	var children []Column
	switch x := c.(type) {
	case *ColNullable:
		return visit(x.Inner)
	case *ColArray:
		return visit(x.Values)
	case *ColLowCardinality:
		return visit(x.Dictionary)
	case *ColSimpleAggregate:
		return visit(x.Column)
	case *ColMap:
		children = []Column{x.Keys, x.Values}
	case *ColTuple:
		return visitNamed(visit, x.Fields)
	case *ColVariant:
		children = x.columns
	case *ColGeometry:
		x.init()
		children = x.columns
	case *ColDynamic:
		children = x.columns
	case *ColJSON:
		return visitNamed(visit, x.typed, x.dynamic)
	}
	for _, child := range children {
		if err := visit(child); err != nil {
			return err
		}
	}
	return nil
}

func validateColumnTree(c Column, depth int) error {
	if isNilColumn(c) || depth > chtype.MaxNestingDepth {
		return fmt.Errorf("nativeblock: missing column or excessive nesting")
	}
	return columnChildren(c, func(child Column) error { return validateColumnTree(child, depth+1) })
}

func (b *Block) checkCounts() error {
	if err := checkCount(len(b.Columns), maxColumns); err != nil {
		return err
	}
	return checkCount(b.Rows, maxRows)
}

// Validate checks the block shape and type declarations.
func (b *Block) Validate() error {
	if err := b.checkCounts(); err != nil {
		return err
	}
	for _, col := range b.Columns {
		if err := validateColumnTree(col.Column, 0); err != nil {
			return fmt.Errorf("nativeblock: column %q: %w", col.Name, err)
		}
		if err := checkChildren(b.Rows, col.Column); err != nil {
			return fmt.Errorf("nativeblock: column %q: %w", col.Name, err)
		}
		typ := col.Column.Type()
		if len(col.Name) > maxPathLen || len(typ) > maxTypeLen {
			return wire.ErrSizeLimitExceeded
		}
		if _, err := chtype.Parse(typ); err != nil {
			return fmt.Errorf("nativeblock: column %q: %w", col.Name, err)
		}
	}
	return nil
}

func (b *Block) encode(w output, revision int) error {
	if revision == RevisionTCP {
		_ = b.Info.encode(w.Writer)
	}
	_ = w.WriteLen(len(b.Columns))
	if err := w.WriteLen(b.Rows); err != nil {
		return err
	}
	for _, col := range b.Columns {
		if err := w.str(col.Name); err != nil {
			return err
		}
		if err := w.str(col.Column.Type()); err != nil {
			return err
		}
		if revision == RevisionTCP {
			if err := w.WriteUInt8(0); err != nil {
				return err
			}
		}
		if b.Rows != 0 {
			if err := encodeStates(w, col.Column); err != nil {
				return fmt.Errorf("nativeblock: column %q state: %w", col.Name, err)
			}
			if err := writeColumn(w, col.Column); err != nil {
				return fmt.Errorf("nativeblock: column %q body: %w", col.Name, err)
			}
		}
	}
	return w.Err()
}

type encodeValidator interface{ validateEncode() error }

func validateColumnForEncode(c Column, rows, depth int, checkRows bool) error {
	if isNilColumn(c) || depth > chtype.MaxNestingDepth {
		return fmt.Errorf("nativeblock: missing column or excessive nesting")
	}
	if checkRows && c.Rows() != rows {
		return fmt.Errorf("nativeblock: missing child or child has wrong row count (want %d)", rows)
	}
	if v, ok := c.(encodeValidator); ok {
		if err := v.validateEncode(); err != nil {
			return err
		}
	}
	if _, builtin := c.(interface{ encode(output) error }); !builtin {
		if _, err := chtype.Parse(c.Type()); err != nil {
			return err
		}
	}
	childRows, childCheck := 0, false
	var offs []uint64
	switch x := c.(type) {
	case *ColNullable, *ColSimpleAggregate, *ColTuple:
		childRows, childCheck = c.Rows(), true
	case *ColArray:
		offs, childCheck = x.Offsets, true
	case *ColMap:
		offs, childCheck = x.Offsets, true
	case *ColJSON:
		if x.Mode == JSONString {
			return nil
		}
		childRows, childCheck = x.rows, true
	}
	if offs != nil {
		var end uint64
		if err := checkOffsets(offs, &end); err != nil {
			return err
		}
		childRows = int(end)
	}
	return columnChildren(c, func(child Column) error { return validateColumnForEncode(child, childRows, depth+1, childCheck) })
}

func (b *Block) validateEncode(revision int) error {
	if err := checkRevision(revision); err != nil {
		return err
	}
	if err := b.checkCounts(); err != nil {
		return err
	}
	for _, col := range b.Columns {
		if err := validateColumnForEncode(col.Column, b.Rows, 0, true); err != nil {
			return fmt.Errorf("nativeblock: column %q: %w", col.Name, err)
		}
		if len(col.Name) > maxPathLen || len(col.Column.Type()) > maxTypeLen {
			return wire.ErrSizeLimitExceeded
		}
	}
	return nil
}

// Encode buffers one block in w. The caller owns flushing w.
func (b *Block) Encode(w *wire.Writer, revision int) error {
	if err := b.validateEncode(revision); err != nil {
		return err
	}
	return b.encode(output{Writer: w}, revision)
}

// EncodeTo streams a plain block to dst.
func (b *Block) EncodeTo(dst io.Writer, revision int) error {
	if err := b.validateEncode(revision); err != nil {
		return err
	}
	w := bufpool.WireWriter(dst)
	defer bufpool.PutWireWriter(w)
	if err := b.encode(output{Writer: w, stream: true}, revision); err != nil {
		return err
	}
	return w.Flush()
}

// EncodeFramed writes one block followed by a frame boundary.
func (b *Block) EncodeFramed(dst *chframe.FrameWriter, revision int) error {
	if err := b.EncodeTo(dst, revision); err != nil {
		return err
	}
	return dst.Flush()
}

// Decode reads exactly one logical block and replaces b on success.
func (b *Block) Decode(r *wire.Reader, revision int) error {
	if err := checkRevision(revision); err != nil {
		return err
	}
	result := Block{Info: BlockInfo{BucketNum: -1}}
	if revision == RevisionTCP {
		if err := result.Info.decode(r); err != nil {
			return err
		}
	}
	n, err := readCount(r, maxColumns, false)
	if err != nil {
		return err
	}
	if result.Rows, err = readCount(r, maxRows, false); err != nil {
		return err
	}
	result.Columns = make([]NamedColumn, 0, min(n, 64))
	for range n {
		name, err := readText(r, maxPathLen)
		if err != nil {
			return err
		}
		typ, err := readText(r, maxTypeLen)
		if err != nil {
			return err
		}
		if revision == RevisionTCP {
			if flag, err := r.ReadByte(); err != nil {
				return err
			} else if flag != 0 {
				return fmt.Errorf("nativeblock: unsupported custom serialization byte %d for %q", flag, name)
			}
		}
		col, err := InferColumn(typ)
		if err != nil {
			return fmt.Errorf("nativeblock: column %q: %w", name, err)
		}
		if result.Rows != 0 {
			if err := decodeStates(r, 0, col); err != nil {
				return fmt.Errorf("nativeblock: column %q state: %w", name, err)
			}
			if err := col.DecodeColumn(r, result.Rows); err != nil {
				return fmt.Errorf("nativeblock: column %q body: %w", name, err)
			}
		}
		result.Columns = append(result.Columns, NamedColumn{Name: name, Column: col})
	}
	*b = result
	return nil
}

func (b *Block) DecodeFrom(src io.Reader, revision int) error {
	r := bufpool.WireReader(src)
	defer bufpool.PutWireReader(r)
	return b.Decode(r, revision)
}
