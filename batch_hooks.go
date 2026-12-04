package ckom

import "context"

// TypedBatch exposes typed column buffers and row checkpoints for a batch.
type TypedBatch struct{ writer *BatchWriter }

func NewTypedBatch[E Engine](ctx context.Context, runner Runner, table Table[E], cols ...WriteColumn) (*TypedBatch, error) {
	writer, err := Batch(ctx, runner, table, cols...)
	if err != nil {
		return nil, err
	}
	return WrapBatch(writer), nil
}

func WrapBatch(writer *BatchWriter) *TypedBatch { return &TypedBatch{writer: writer} }

type BatchColumn[T any] struct {
	writer *BatchWriter
	index  int
	direct *[]T
}

func BindBatchColumn[T any](batch *TypedBatch, col WritableCol[T]) (BatchColumn[T], error) {
	return bindBatchColumn[T](batch, col)
}

func BindBatchEphemeralColumn[T any](batch *TypedBatch, col EphemeralCol[T]) (BatchColumn[T], error) {
	return bindBatchColumn[T](batch, col)
}

func bindBatchColumn[T any](batch *TypedBatch, col WriteColumn) (BatchColumn[T], error) {
	if batch == nil || batch.writer == nil {
		return BatchColumn[T]{}, invalidConfig("missing typed batch")
	}
	writer := batch.writer
	writer.mu.Lock()
	defer writer.mu.Unlock()
	index, err := writer.columnIndex(col)
	if err != nil {
		return BatchColumn[T]{}, err
	}
	return BatchColumn[T]{writer, index, batchDirectColumn[T](writer.columns[index].Column)}, nil
}

func (c BatchColumn[T]) Append(value T) error {
	return c.AppendSlice([]T{value})
}

func (c BatchColumn[T]) AppendSlice(values []T) error {
	if c.writer == nil {
		return invalidConfig("unbound batch column")
	}
	c.writer.mu.Lock()
	defer c.writer.mu.Unlock()
	if err := c.writer.writable(); err != nil {
		return err
	}
	if c.direct != nil {
		*c.direct = append(*c.direct, values...)
		return nil
	}
	return batchAppend(c.writer, c.index, values)
}

type BatchCheckpoint struct {
	writer     *BatchWriter
	generation uint64
	lengths    []int
}

func (b *TypedBatch) Checkpoint() BatchCheckpoint {
	if b == nil || b.writer == nil {
		return BatchCheckpoint{}
	}
	w := b.writer
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.busy {
		return BatchCheckpoint{}
	}
	point := BatchCheckpoint{w, w.generation, make([]int, len(w.columns))}
	for i, c := range w.columns {
		point.lengths[i] = c.Column.Rows()
	}
	return point
}

func (b *TypedBatch) CommitRow(point BatchCheckpoint) error {
	if b == nil || b.writer == nil {
		return invalidConfig("missing typed batch")
	}
	w := b.writer
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.validateCheckpoint(point); err != nil {
		return err
	}
	n := point.lengths[0]
	for i, c := range w.columns {
		if point.lengths[i] != n || c.Column.Rows() != n+1 {
			return invalidConfig("committing a row requires exactly one value in every column")
		}
	}
	return nil
}

func (b *TypedBatch) Rollback(point BatchCheckpoint) error {
	if b == nil || b.writer == nil {
		return invalidConfig("missing typed batch")
	}
	w := b.writer
	w.mu.Lock()
	var cleanup batchCleanup
	defer func() {
		w.mu.Unlock()
		cleanup.run(context.Background(), nil)
	}()
	if err := w.validateCheckpoint(point); err != nil {
		return err
	}
	for i, c := range w.columns {
		if err := truncateColumn(c.Column, point.lengths[i]); err != nil {
			err = validationError("batch rollback", err)
			cleanup = w.complete(err, true)
			return err
		}
	}
	return nil
}

func (b *BatchWriter) validateCheckpoint(point BatchCheckpoint) error {
	if b.closed || b.busy || point.writer != b || point.generation != b.generation || len(point.lengths) == 0 || len(point.lengths) != len(b.columns) {
		return invalidConfig("stale or foreign batch checkpoint")
	}
	for i, c := range b.columns {
		if point.lengths[i] > c.Column.Rows() {
			return invalidConfig("batch checkpoint is ahead of the buffer")
		}
	}
	return nil
}

func (b *TypedBatch) Rows() int {
	if b == nil || b.writer == nil {
		return 0
	}
	return b.writer.Rows()
}

func (b *TypedBatch) Flush(ctx context.Context) error {
	if b == nil || b.writer == nil {
		return invalidConfig("missing typed batch")
	}
	return b.writer.Flush(ctx)
}

func (b *TypedBatch) Send(ctx context.Context) error {
	if b == nil || b.writer == nil {
		return invalidConfig("missing typed batch")
	}
	return b.writer.Send(ctx)
}

func (b *TypedBatch) Abort(ctx context.Context) error {
	if b == nil || b.writer == nil {
		return invalidConfig("missing typed batch")
	}
	return b.writer.Abort(ctx)
}
