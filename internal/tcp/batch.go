package tcp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

var errBatchDone = errors.New("tcp: batch is finished")

// Batch owns an INSERT exchange. Column buffers are for a single producer;
// Abort may interrupt a pending Flush or Send.
type Batch struct {
	x     *exchange
	mu    sync.Mutex
	tuple nativeblock.ColTuple
}

func (c *Client) PrepareBatch(ctx context.Context, req QueryRequest) (*Batch, error) {
	req.SQL = sqllex.NativeBatchSQL(req.SQL)
	x, err := c.start(ctx, req)
	if err != nil {
		return nil, err
	}
	sample, err := x.next(ctx)
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && (sample == nil || sample.Rows != 0) {
		err = errors.New("tcp: expected an empty INSERT sample schema")
	}
	if err != nil {
		return nil, x.finishOperation(ctx, err)
	}
	return &Batch{x: x, tuple: nativeblock.ColTuple{Fields: sample.Columns}}, nil
}

func (b *Batch) Columns() []nativeblock.NamedColumn { return slices.Clone(b.tuple.Fields) }

func (b *Batch) Column(idx int) nativeblock.Column {
	if idx < 0 || idx >= len(b.tuple.Fields) {
		return nil
	}
	return b.tuple.Fields[idx].Column
}

// AppendRow appends values in the order returned by the server sample.
func (b *Batch) AppendRow(vals ...any) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if done, err := b.x.status(); done {
		return cmp.Or(err, errBatchDone)
	}
	for _, field := range b.tuple.Fields {
		if field.Column.Rows() != b.tuple.Rows() {
			return errors.New("tcp: batch columns have different row counts")
		}
	}
	return b.tuple.AppendAny(vals)
}

func (b *Batch) Flush(ctx context.Context) error {
	if ctx == nil {
		return errMissingContext
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	unwatch := b.x.watch(ctx)
	defer unwatch()
	return b.flush(ctx)
}

func (b *Batch) flush(ctx context.Context) error {
	if done, err := b.x.status(); done {
		return cmp.Or(err, errBatchDone)
	}
	if ctx.Err() != nil {
		return b.x.finishOperation(ctx, ctx.Err())
	}
	block, err := nativeblock.NewBlock(b.tuple.Fields...)
	if err != nil {
		return err
	}
	if block.Rows == 0 {
		return nil
	}
	if err := b.x.sendData("", block); err != nil {
		return b.x.finishOperation(ctx, fmt.Errorf("tcp: flush batch: %w", err))
	}
	b.tuple.Reset()
	if done, err := b.x.status(); done {
		return err
	}
	return nil
}

// FlushBlock sends a caller-owned block without copying it into the sample.
func (b *Batch) FlushBlock(ctx context.Context, block *nativeblock.Block) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if done, err := b.x.status(); done {
		return cmp.Or(err, errBatchDone)
	}
	if err := ctx.Err(); err != nil {
		return b.x.finishOperation(ctx, err)
	}
	unwatch := b.x.watch(ctx)
	defer unwatch()
	if err := b.x.sendData("", block); err != nil {
		return b.x.finishOperation(ctx, fmt.Errorf("tcp: flush batch: %w", err))
	}
	if done, err := b.x.status(); done {
		return err
	}
	return nil
}

// Send finishes the batch and returns the previously recorded outcome on repeat calls.
func (b *Batch) Send(ctx context.Context) error {
	if ctx == nil {
		return errMissingContext
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if done, err := b.x.status(); done {
		return err
	}
	unwatch := b.x.watch(ctx)
	defer unwatch()
	if err := b.flush(ctx); err != nil {
		return b.x.finish(err, true)
	}
	if err := b.x.sendData("", &nativeblock.Block{}); err != nil {
		return b.x.finishOperation(ctx, fmt.Errorf("tcp: end batch: %w", err))
	}
	return b.x.drain(ctx)
}

func (b *Batch) Abort() error {
	return b.x.abandon()
}
