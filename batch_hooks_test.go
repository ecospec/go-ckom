package ckom

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
)

func TestRuntimeTypedBatchRollback(t *testing.T) {
	var nilCol BatchColumn[uint64]
	requireKind(t, nilCol.Append(uint64(0)), ErrorKindClientValidation)
	_, err := BindBatchColumn(nil, Column("x", UInt64()))
	requireKind(t, err, ErrorKindClientValidation)
	var nilBatch *TypedBatch
	runtimeWant(t, nilBatch.Checkpoint().writer, nil)
	requireKind(t, nilBatch.CommitRow(BatchCheckpoint{}), ErrorKindClientValidation)
	requireKind(t, nilBatch.Rollback(BatchCheckpoint{}), ErrorKindClientValidation)

	tb := NewTableBuilder("typed_batch", Memory{})
	n := AddColumn(tb, Column("n", UInt64()).RequiredOnInsert())
	lists := AddColumn(tb, Column("items", Array(Int32())))
	e := AddColumn(tb, Column("helper", String()).Ephemeral())
	table := tb.Build()
	record := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: record})
	ctx := t.Context()
	b, err := NewTypedBatch(ctx, c, table)
	runtimeMust(t, err)
	p := b.Checkpoint()
	id, err := BindBatchColumn(b, n)
	runtimeMust(t, err)
	if _, ok := b.writer.columns[id.index].Column.(interface{ AppendSlice([]uint64) }); !ok {
		t.Fatal("UInt64 buffer does not have a typed fast path")
	}
	values, err := BindBatchColumn(b, lists)
	runtimeMust(t, err)
	helper, err := BindBatchEphemeralColumn(b, e)
	runtimeMust(t, err)
	_, err = BindBatchColumn(b, Column("missing", Int8()))
	requireKind(t, err, ErrorKindClientValidation)
	runtimeMust(t, id.Append(uint64(5)))
	runtimeMust(t, values.Append([]int32{1, 2}))
	requireKind(t, b.CommitRow(p), ErrorKindClientValidation)
	runtimeMust(t, helper.Append("one"))
	runtimeMust(t, b.CommitRow(p))
	runtimeWant(t, b.Rows(), 1)

	keep := b.Checkpoint()
	runtimeMust(t, id.AppendSlice([]uint64{6, 7}))
	runtimeMust(t, values.AppendSlice([][]int32{{3}, {4}}))
	runtimeMust(t, helper.AppendSlice([]string{"two", "three"}))
	requireKind(t, b.CommitRow(keep), ErrorKindClientValidation)
	runtimeMust(t, b.Rollback(keep))
	runtimeWant(t, b.Rows(), 1)
	runtimeMust(t, b.Rollback(keep))
	requireKind(t, b.Rollback(BatchCheckpoint{}), ErrorKindClientValidation)

	requireKind(t, b.writer.AppendRow(uint64(2), "bad", "a"), ErrorKindClientValidation)
	runtimeWant(t, b.Rows(), 1)
	runtimeMust(t, b.writer.AppendRow(uint64(8), []int32{5}, "four"))
	runtimeMust(t, b.Flush(ctx))
	requireKind(t, b.Rollback(keep), ErrorKindClientValidation)
	runtimeWant(t, b.Rows(), 0)

	runtimeMust(t, id.Append(uint64(9)))
	runtimeMust(t, values.Append([]int32{6}))
	runtimeMust(t, helper.Append("five"))
	runtimeMust(t, b.Send(ctx))
	runtimeMust(t, b.Send(ctx))
	runtimeMust(t, b.Abort(ctx))
	runtimeWant(t, b.Rows(), 0)
	requireKind(t, id.Append(uint64(10)), ErrorKindClientValidation)
	runtimeWant(t, b.Checkpoint().writer, nil)
	requireKind(t, b.Flush(ctx), ErrorKindClientValidation)
	reqs := record.Requests()
	runtimeWant(t, len(reqs), 1)
	runtimeWant(t, strings.HasSuffix(reqs[0].SQL, "FORMAT Native"), true)
	reader := strings.NewReader(reqs[0].Body)
	var result []uint64
	for reader.Len() > 0 {
		block := new(nativeblock.Block)
		runtimeMust(t, block.DecodeFrom(reader, nativeblock.RevisionHTTP))
		for row := range block.Rows {
			result = append(result, block.Columns[0].Column.RowAny(row).(uint64))
		}
	}
	runtimeWant(t, reflect.DeepEqual(result, []uint64{5, 8, 9}), true)
}

func TestRuntimeBatchAppendErrorsAndTerminalResult(t *testing.T) {
	tb := NewTableBuilder("batch_test", Memory{})
	n := AddColumn(tb, Column("n", UInt64()).RequiredOnInsert())
	s := AddColumn(tb, Column("s", FixedString(2)))
	nullable := AddColumn(tb, Column("nullable", Nullable(String())))
	e := AddColumn(tb, Column("ep", String()).Ephemeral())
	table := tb.Build()
	rec := NewRecordingTransport(nil)
	c := runtimeClient(t, Config{Transport: rec})
	ctx := t.Context()
	b, err := Batch(ctx, c, table, n, s, nullable, e)
	runtimeMust(t, err)
	_, err = Batch(ctx, nil, table)
	requireKind(t, err, ErrorKindClientValidation)
	_, err = Batch(ctx, c, Table[Memory]{})
	requireKind(t, err, ErrorKindClientValidation)
	_, err = Batch(ctx, c, table, s)
	requireKind(t, err, ErrorKindClientValidation)
	_, err = Batch(ctx, c, table, n, n)
	requireKind(t, err, ErrorKindClientValidation)
	_, err = Batch(ctx, c, NewTable("empty_batch", Memory{}))
	requireKind(t, err, ErrorKindClientValidation)
	_, err = Batch(ctx, c, table, n, Column("x", String()))
	requireKind(t, err, ErrorKindClientValidation)
	requireKind(t, AppendColumn(nil, n, []uint64{1}), ErrorKindClientValidation)
	requireKind(t, b.AppendRow(uint64(1)), ErrorKindClientValidation)
	runtimeMust(t, b.Flush(ctx))
	runtimeMust(t, AppendColumn(b, n, []uint64{1}))
	runtimeMust(t, AppendColumn(b, s, []string{"a"}))
	runtimeMust(t, AppendDefaultColumn(b, nullable, []cktype.Option[cktype.Option[string]]{cktype.Some(cktype.Some("x"))}))
	runtimeMust(t, AppendEphemeralColumn(b, e, []string{"one"}))
	runtimeWant(t, b.Rows(), 1)
	requireKind(t, AppendColumn(b, s, []string{"b", "too long"}), ErrorKindClientValidation)
	runtimeWant(t, b.columns[1].Column.Rows(), 1)
	runtimeWant[any](t, b.columns[1].Column.RowAny(0), "a\x00")
	requireKind(t, AppendDefaultColumn(b, nullable, []cktype.Option[cktype.Option[string]]{cktype.Null[cktype.Option[string]](), cktype.None[cktype.Option[string]]()}), ErrorKindClientValidation)
	runtimeWant(t, b.columns[2].Column.Rows(), 1)
	runtimeWant[any](t, b.columns[2].Column.RowAny(0), "x")
	runtimeMust(t, b.Send(ctx))
	runtimeWant(t, len(rec.Requests()), 1)
	requireKind(t, b.AppendRow(uint64(1)), ErrorKindClientValidation)
	requireKind(t, AppendColumn(b, n, []uint64{1}), ErrorKindClientValidation)

	empty, err := Batch(ctx, c, table, n)
	runtimeMust(t, err)
	requireKind(t, AppendColumn(empty, s, []string{"z"}), ErrorKindClientValidation)
	runtimeMust(t, empty.Send(ctx))
	runtimeWant(t, len(rec.Requests()), 1)
	incomplete, err := Batch(ctx, c, table, n, s)
	runtimeMust(t, err)
	runtimeMust(t, AppendColumn(incomplete, n, []uint64{1, 2}))
	requireKind(t, incomplete.AppendRow(uint64(3), "ba"), ErrorKindClientValidation)
	requireKind(t, incomplete.Flush(ctx), ErrorKindClientValidation)
	err = incomplete.Send(ctx)
	requireKind(t, err, ErrorKindClientValidation)
	runtimeWant(t, incomplete.Send(ctx), err)
	runtimeMust(t, incomplete.Abort(ctx))

	abort, err := Batch(ctx, c, table, n)
	runtimeMust(t, err)
	runtimeMust(t, abort.AppendRow(uint64(1)))
	runtimeMust(t, abort.Abort(ctx))
	requireKind(t, abort.Send(ctx), ErrorKindAborted)

	var zero BatchWriter
	_, err = zero.alignedRows()
	requireKind(t, err, ErrorKindClientValidation)
	runtimeWant(t, zero.Rows(), 0)
}

func TestRuntimeBatchHTTPStreaming(t *testing.T) {
	recv := make(chan *nativeblock.Block, 4)
	requests := make(chan string, 1)
	tr := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		requests <- r.URL.Query().Get("query")
		for {
			block := new(nativeblock.Block)
			err := block.DecodeFrom(r.Body, nativeblock.RevisionHTTP)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			recv <- block
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	c := runtimeClient(t, Config{RoundTripper: tr})
	id := Column("id", UInt64())
	table := NewTable("http_batch", Memory{}, TableOptions{Columns: []AnyColumn{id}})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	b, err := Batch(ctx, c, table, id)
	runtimeMust(t, err)
	runtimeMust(t, AppendColumn(b, id, []uint64{1, 2}))
	runtimeMust(t, b.Flush(ctx))
	select {
	case block := <-recv:
		runtimeWant(t, block.Rows, 2)
		runtimeWant[any](t, block.Columns[0].Column.RowAny(1), uint64(2))
	case <-ctx.Done():
		t.Fatal("Flush buffered the block instead of streaming it")
	}
	runtimeMust(t, b.AppendRow(uint64(3)))
	runtimeMust(t, b.Send(ctx))
	runtimeWant(t, (<-recv).Rows, 1)
	runtimeWant(t, <-requests, "INSERT INTO `http_batch` (`id`)\nFORMAT Native")
}

type runtimeBatchTransport struct {
	*runtimeTestBatch
	startErr error
}

func (*runtimeBatchTransport) Execute(context.Context, TransportRequest) (TransportResponse, error) {
	return TransportResponse{}, nil
}
func (t *runtimeBatchTransport) PrepareBatch(_ context.Context, r TransportRequest, cols []TransportColumn) (TransportBatch, error) {
	if len(cols) != 1 || cols[0].Name != "id" || r.Format != "Native" {
		return nil, errors.New("wrong batch metadata")
	}
	if t.runtimeTestBatch == nil {
		return nil, t.startErr
	}
	return t.runtimeTestBatch, t.startErr
}

type runtimeTestBatch struct {
	blocks                      [][][]any
	flushErr, sendErr, abortErr error
	aborts, sends               int
}

func (b *runtimeTestBatch) Flush(_ context.Context, columns [][]any) error {
	b.blocks = append(b.blocks, columns)
	return b.flushErr
}
func (b *runtimeTestBatch) Send(context.Context) error  { b.sends++; return b.sendErr }
func (b *runtimeTestBatch) Abort(context.Context) error { b.aborts++; return b.abortErr }

func TestRuntimeCustomBatchLifecycle(t *testing.T) {
	id := Column("id", UInt64())
	table := NewTable("custom_batch", Memory{}, TableOptions{Columns: []AnyColumn{id}})
	failure := errors.New("batch transport error")
	for _, kind := range []string{"prepare", "flush", "send", "abort", "missing", "success"} {
		t.Run(kind, func(t *testing.T) {
			inner := new(runtimeTestBatch)
			tr := &runtimeBatchTransport{runtimeTestBatch: inner}
			switch kind {
			case "prepare":
				tr.startErr = failure
			case "flush":
				inner.flushErr = failure
			case "send":
				inner.sendErr = failure
			case "abort":
				inner.abortErr = failure
			case "missing":
				tr.runtimeTestBatch = nil
			}
			var ends []QueryEnd
			c := runtimeClient(t, Config{Transport: tr, Plugins: []QueryPlugin{runtimePlugin(func(_ context.Context, s QueryStart) QueryScope {
				runtimeWant(t, s.Format, "Native")
				return QueryScope{Finish: func(e QueryEnd) { ends = append(ends, e) }}
			})}})
			b, err := Batch(t.Context(), c, table)
			runtimeMust(t, err)
			runtimeMust(t, b.AppendRow(uint64(1)))
			switch kind {
			case "abort":
				runtimeMust(t, b.Flush(t.Context()))
				runtimeWant(t, errors.Is(b.Abort(t.Context()), failure), true)
				runtimeWant(t, inner.aborts, 1)
			case "missing":
				requireKind(t, b.Send(t.Context()), ErrorKindClientValidation)
			case "flush":
				runtimeWant(t, errors.Is(b.Flush(t.Context()), failure), true)
				runtimeWant(t, inner.aborts, 1)
				runtimeWant(t, errors.Is(b.Send(t.Context()), failure), true)
			case "success":
				runtimeMust(t, b.Send(t.Context()))
				runtimeMust(t, b.Send(t.Context()))
				runtimeWant(t, inner.sends, 1)
				runtimeWant[any](t, inner.blocks[0][0][0], uint64(1))
			default:
				err := b.Send(t.Context())
				runtimeWant(t, errors.Is(err, failure), true)
				runtimeWant(t, b.Send(t.Context()), err)
			}
			runtimeWant(t, len(ends), 1)
		})
	}
}

func TestRuntimeNativeBatch(t *testing.T) {
	dial := runtimeNativeDial(t, func(peer runtimeTCPPeer) {
		_, sql, _ := peer.query(t)
		runtimeWant(t, sql, "INSERT INTO `native_batch` (`id`) FORMAT Native")
		peer.block(t, tcp.ServerCodeData, "id")
		for _, want := range []uint64{5, 6} {
			block := peer.data(t)
			runtimeWant(t, block.Rows, 1)
			runtimeWant[any](t, block.Columns[0].Column.RowAny(0), want)
		}
		runtimeWant(t, peer.data(t).Rows, 0)
		peer.packet(t, tcp.ServerCodeEndOfStream)
	})
	c := runtimeClient(t, Config{Addrs: []string{"native:9000"}, DialContext: dial})
	id := Column("id", UInt64())
	table := NewTable("native_batch", Memory{}, TableOptions{Columns: []AnyColumn{id}})
	b, err := Batch(t.Context(), c, table)
	runtimeMust(t, err)
	runtimeMust(t, AppendColumn(b, id, []uint64{5}))
	runtimeMust(t, b.Flush(t.Context()))
	runtimeMust(t, b.AppendRow(uint64(6)))
	runtimeMust(t, b.Send(t.Context()))
}

func TestRuntimeHTTPUploadAndOfflineRecorder(t *testing.T) {
	var count atomic.Int64
	var body bytes.Buffer
	tr := runtimeRoundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		count.Add(1)
		runtimeWant(t, r.URL.Query().Get("query"), "INSERT INTO `data` FORMAT JSONEachRow")
		_, err := io.Copy(&body, r.Body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	inner, err := NewHTTPTransport(Config{RoundTripper: tr})
	runtimeMust(t, err)
	rec := NewRecordingTransport(inner)
	c := runtimeClient(t, Config{Transport: rec})
	runtimeMust(t, InsertJSONEachRow(t.Context(), c, TableRef{Name: "data"}, []map[string]any{{"id": uint64(5)}}))
	runtimeWant(t, count.Load(), int64(1))
	runtimeWant(t, body.String(), "{\"id\":5}\n")
	runtimeWant(t, rec.Requests()[0].Body, body.String())
}
