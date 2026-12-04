package httpch

import (
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

const (
	rowBinary                  = "RowBinary"
	rowBinaryWithNamesAndTypes = "RowBinaryWithNamesAndTypes"
)

type RowBinaryStream struct {
	streamState
	pos     *readPosition
	columns []chtype.ColumnSchema
	row     []any
}

func validateColumns(columns []chtype.ColumnSchema) error {
	if len(columns) == 0 {
		return validation("RowBinary requires a schema")
	}
	for _, col := range columns {
		if col.Type.Kind() == chtype.Invalid {
			return validation("invalid RowBinary column type")
		}
	}
	return nil
}

func (t *Transport) QueryRowBinary(ctx context.Context, req QueryRequest, schema []chtype.ColumnSchema) (*RowBinaryStream, error) {
	if err := validateColumns(schema); err != nil {
		return nil, err
	}
	return t.queryRowBinary(ctx, req, rowBinary, slices.Clone(schema))
}

func (t *Transport) QueryRowBinaryWithNamesAndTypes(ctx context.Context, req QueryRequest) (*RowBinaryStream, error) {
	return t.queryRowBinary(ctx, req, rowBinaryWithNamesAndTypes, nil)
}

type readPosition struct {
	io.Reader
	total int64
}

func (r *readPosition) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.total += int64(n)
	return n, err
}

func (t *Transport) queryRowBinary(ctx context.Context, req QueryRequest, format string, schema []chtype.ColumnSchema) (*RowBinaryStream, error) {
	r, err := t.openStream(ctx, req, format)
	if err != nil {
		return nil, err
	}
	pos := &readPosition{Reader: r}
	input := pool.BufferedReader(pos)
	s := &RowBinaryStream{
		streamState: streamState{response: r, input: input, wire: pool.WireReader(input)}, pos: pos, columns: schema,
	}
	if format == rowBinaryWithNamesAndTypes {
		if _, err := input.Peek(1); err != nil {
			if errors.Is(err, io.EOF) {
				s.stop(nil)
				_ = s.Close()
				return s, s.Err()
			}
			s.stop(err)
			_ = s.Close()
			return nil, s.Err()
		}
		s.columns, err = chtype.ReadRowBinaryHeader(s.wire)
		if err != nil {
			s.stop(unexpectedEOF(err))
			_ = s.Close()
			return nil, s.Err()
		}
	}
	return s, nil
}

func (s *RowBinaryStream) Columns() []chtype.ColumnSchema { return slices.Clone(s.columns) }
func (s *RowBinaryStream) Row() []any                     { return s.row }

func (s *RowBinaryStream) Next() bool {
	if !s.begin() {
		return false
	}
	defer s.end()
	if _, err := s.input.Peek(1); err != nil {
		return s.stopAtBoundary(err)
	}
	start := s.pos.total - int64(s.input.Buffered())
	row := make([]any, len(s.columns))
	for i, col := range s.columns {
		val, err := chtype.ReadRowBinaryValue(s.wire, col.Type)
		if err != nil {
			return s.stop(unexpectedEOF(err))
		}
		row[i] = val
	}
	if s.pos.total-int64(s.input.Buffered()) == start {
		return s.stop(errors.New("RowBinary row consumed no data"))
	}
	if s.stopped.Load() {
		return false
	}
	s.row = row
	s.delivered++
	return true
}

func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (t *Transport) InsertRowBinary(ctx context.Context, req InsertRequest, schema []chtype.ColumnSchema, withNamesAndTypes bool, producer func(context.Context, func([]any) error) error) error {
	if producer == nil {
		return validation("missing RowBinary producer")
	}
	if err := validateColumns(schema); err != nil {
		return err
	}
	schema = slices.Clone(schema)
	format := rowBinary
	var header []byte
	if withNamesAndTypes {
		format = rowBinaryWithNamesAndTypes
		w := wire.NewWriter(nil)
		if err := chtype.WriteRowBinaryHeader(w, schema); err != nil {
			return validation("invalid RowBinary header")
		}
		header = w.Bytes()
	}
	return t.insert(ctx, req, format, "application/octet-stream", func(ctx context.Context, dst io.Writer) error {
		if len(header) != 0 {
			if _, err := wire.WriteFull(dst, header); err != nil {
				return err
			}
		}
		w := pool.WireWriter(dst)
		defer pool.PutWireWriter(w)
		return emitRows(ctx, producer, func(row []any) error {
			if len(row) != len(schema) {
				return errors.New("RowBinary row width does not match the schema")
			}
			for i, col := range schema {
				if err := chtype.WriteRowBinaryValue(w, col.Type, row[i]); err != nil {
					return err
				}
			}
			return w.Flush()
		})
	})
}

func (t *Transport) insert(ctx context.Context, req InsertRequest, format, contentType string, produce func(context.Context, io.Writer) error) error {
	switch {
	case req.SQL != "":
		if req.Table != "" || len(req.Columns) != 0 || sqllex.ClassifyOperation(req.SQL) != "INSERT" {
			return validation("insert requires INSERT SQL or a table and optional columns")
		}
	default:
		table, err := sqllex.QuoteQualifiedName(req.Table)
		if err != nil || strings.Count(req.Table, ".") > 1 {
			return validation("invalid insert table")
		}
		req.SQL = "INSERT INTO " + table
		if len(req.Columns) > 0 {
			cols := make([]string, len(req.Columns))
			for i, name := range req.Columns {
				col, err := sqllex.QuoteIdentifier(name)
				if err != nil {
					return validation("invalid insert column")
				}
				cols[i] = col
			}
			req.SQL += " (" + strings.Join(cols, ", ") + ")"
		}
	}
	p, err := t.statement(ctx, req.QueryRequest, format, false, false, true)
	if err != nil {
		return err
	}
	p.legacyOnEOF = true
	p.headers.Set("Content-Type", contentType)
	p.produce = produce
	r, err := t.send(ctx, p)
	if err != nil {
		return err
	}
	_, readErr := io.Copy(io.Discard, r)
	return r.finish(readErr)
}

func produceSlice[T any](rows []T) func(context.Context, func(T) error) error {
	return func(_ context.Context, emit func(T) error) error {
		for _, row := range rows {
			if err := emit(row); err != nil {
				return err
			}
		}
		return nil
	}
}

func emitRows[T any](ctx context.Context, producer func(context.Context, func(T) error) error, write func(T) error) error {
	var emitErr error
	err := producer(ctx, func(row T) error {
		emitErr = cmp.Or(emitErr, ctx.Err())
		if emitErr == nil {
			emitErr = write(row)
		}
		return emitErr
	})
	return cmp.Or(err, emitErr)
}
