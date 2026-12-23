// Copyright 2016-2023 ClickHouse, Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Modified from github.com/ClickHouse/ch-go at d9ee203084e4e630b10e8fc2af1a6203e7be69ab,
// proto/progress.go, proto/profile.go, proto/table_columns.go, and proto/exception.go.
// Nested exception handling also draws on github.com/ClickHouse/clickhouse-go at
// 8d1e509ce57219472232d909ea16176470ea36b1, lib/proto/exception.go:10-68.
// Uses bounded wire reads, caps exception depth, and dispatches through the lease owner.
// Full licenses: ../../LICENSES/ch-go-Apache-2.0.txt and ../../LICENSES/clickhouse-go-Apache-2.0.txt.

package tcp

import (
	"context"
	"errors"
	"fmt"

	"github.com/ecospec/go-ckom/internal/errcodes"
	"github.com/ecospec/go-ckom/internal/nativeblock"
	"github.com/ecospec/go-ckom/internal/wire"
)

type Progress struct {
	Rows, Bytes, TotalRows, WroteRows, WroteBytes, ElapsedNs uint64
}

type ProfileInfo struct {
	Rows, Blocks, Bytes       uint64
	AppliedLimit              bool
	RowsBeforeLimit           uint64
	CalculatedRowsBeforeLimit bool
}

type TableColumns struct {
	First, Second string
}

// Handlers run synchronously during the exchange. Profile events and logs
// expose the server's named columns and preserve their original wire types.
type Handlers struct {
	OnProgress      func(Progress)
	OnProfileInfo   func(ProfileInfo)
	OnTotals        func(*nativeblock.Block)
	OnExtremes      func(*nativeblock.Block)
	OnProfileEvents func(*nativeblock.Block)
	OnLogs          func(*nativeblock.Block)
	OnTableColumns  func(TableColumns)
}

type Exception struct {
	Code                 int32
	Name, Message, Stack string
	Nested               []*Exception
}

func (e *Exception) Error() string {
	name := e.Name
	if name == "" {
		name, _ = errcodes.LookupClickHouseError(int(e.Code))
	}
	return fmt.Sprintf("tcp: ClickHouse exception %d (%s): %s", e.Code, name, e.Message)
}

func readException(r *wire.Reader) error {
	var root, parent *Exception
	for range 64 {
		var err error
		e := &Exception{
			Code:    readField(&err, r.ReadInt32),
			Name:    readField(&err, r.ReadString),
			Message: readField(&err, r.ReadString),
			Stack:   readField(&err, r.ReadString),
		}
		nested := readField(&err, r.ReadBool)
		if err != nil {
			return fmt.Errorf("tcp: malformed server exception: %w", err)
		}
		if parent == nil {
			root = e
		} else {
			parent.Nested = []*Exception{e}
		}
		if !nested {
			return root
		}
		parent = e
	}
	return errors.New("tcp: server exception nesting exceeds 64")
}

func (c *Conn) readBlock(compressible bool) (*nativeblock.Block, error) {
	if _, err := c.r.ReadString(); err != nil {
		return nil, err
	}
	r := c.r
	if compressible && c.frWire != nil {
		r = c.frWire
	}
	var block nativeblock.Block
	if err := block.Decode(r, nativeblock.RevisionTCP); err != nil {
		return nil, err
	}
	return &block, nil
}

// next reads auxiliary packets until a Data block or EndOfStream is reached.
func (x *exchange) next(ctx context.Context) (*nativeblock.Block, error) {
	x.reader.Lock()
	defer x.reader.Unlock()
	for {
		if done, err := x.status(); done {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		block, eos, err := x.readPacket(true)
		if err != nil {
			return nil, err
		}
		if eos {
			return nil, nil
		}
		if block != nil {
			return block, nil
		}
	}
}

func (x *exchange) readPacket(dispatch bool) (*nativeblock.Block, bool, error) {
	r := x.conn.r
	code, err := r.ReadUVarInt()
	if err != nil {
		return nil, false, fmt.Errorf("tcp: read query packet: %w", err)
	}
	switch code {
	case ServerCodeEndOfStream:
		if x.conn.fr != nil && x.conn.fr.Buffered() != 0 {
			return nil, false, fmt.Errorf("tcp: %d decompressed bytes remain at EndOfStream", x.conn.fr.Buffered())
		}
		return nil, true, nil
	case ServerCodeException:
		return nil, false, readException(r)
	case ServerCodeData, ServerCodeTotals, ServerCodeExtremes, ServerCodeLog, ServerCodeProfileEvents:
		block, err := x.conn.readBlock(code != ServerCodeLog && code != ServerCodeProfileEvents)
		if err != nil {
			return nil, false, fmt.Errorf("tcp: decode server block (packet %d): %w", code, err)
		}
		if !dispatch {
			return nil, false, nil
		}
		var handler func(*nativeblock.Block)
		switch code {
		case ServerCodeData:
			// A schema-less empty block can precede EndOfStream.
			if len(block.Columns) == 0 && block.Rows == 0 {
				return nil, false, nil
			}
			return block, false, nil
		case ServerCodeTotals:
			x.totals, handler = block, x.handlers.OnTotals
		case ServerCodeExtremes:
			x.extremes, handler = block, x.handlers.OnExtremes
		case ServerCodeLog:
			handler = x.handlers.OnLogs
		case ServerCodeProfileEvents:
			handler = x.handlers.OnProfileEvents
		}
		if handler != nil {
			handler(block)
		}
	case ServerCodeProgress:
		p := Progress{
			Rows:       readField(&err, r.ReadUVarInt),
			Bytes:      readField(&err, r.ReadUVarInt),
			TotalRows:  readField(&err, r.ReadUVarInt),
			WroteRows:  readField(&err, r.ReadUVarInt),
			WroteBytes: readField(&err, r.ReadUVarInt),
		}
		if x.conn.server.EffectiveRevision >= FeatureServerQueryTimeInProgress {
			p.ElapsedNs = readField(&err, r.ReadUVarInt)
		}
		if err == nil && dispatch && x.handlers.OnProgress != nil {
			x.handlers.OnProgress(p)
		}
	case ServerCodeProfileInfo:
		p := ProfileInfo{
			Rows:                      readField(&err, r.ReadUVarInt),
			Blocks:                    readField(&err, r.ReadUVarInt),
			Bytes:                     readField(&err, r.ReadUVarInt),
			AppliedLimit:              readField(&err, r.ReadBool),
			RowsBeforeLimit:           readField(&err, r.ReadUVarInt),
			CalculatedRowsBeforeLimit: readField(&err, r.ReadBool),
		}
		if err == nil && dispatch && x.handlers.OnProfileInfo != nil {
			x.handlers.OnProfileInfo(p)
		}
	case ServerCodeTableColumns:
		p := TableColumns{First: readField(&err, r.ReadString), Second: readField(&err, r.ReadString)}
		if err == nil && dispatch && x.handlers.OnTableColumns != nil {
			x.handlers.OnTableColumns(p)
		}
	default:
		return nil, false, unexpectedPacket("query response", code)
	}
	if err != nil {
		return nil, false, fmt.Errorf("tcp: decode server packet %d: %w", code, err)
	}
	return nil, false, nil
}
