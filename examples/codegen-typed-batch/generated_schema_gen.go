package main

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

// OrdersSelectRow holds a decoded row from orders.
type OrdersSelectRow struct {
	ID           uint64         `db:"id" json:"id"`
	Quantity     uint32         `db:"quantity" json:"quantity"`
	Amount       cktype.Decimal `db:"amount" json:"amount"`
	CreatedAt    time.Time      `db:"created_at" json:"created_at"`
	Channel      string         `db:"channel" json:"channel"`
	ChannelUpper string         `db:"channel_upper" json:"channel_upper"`
}

// OrdersInsertRow holds a writable row for orders. Quantity uses cktype.Option
// so callers explicitly decide whether to send a value or omit the column for
// the server-side DEFAULT 2.
type OrdersInsertRow struct {
	ID        uint64                `db:"id" json:"id"`
	Quantity  cktype.Option[uint32] `db:"quantity" json:"quantity,omitzero"`
	Amount    cktype.Decimal        `db:"amount" json:"amount"`
	CreatedAt time.Time             `db:"created_at" json:"created_at"`
	Channel   string                `db:"channel" json:"channel"`
}

// OrdersRowPlan compiles a reusable zero-allocation RowPlan for OrdersSelectRow.
func OrdersRowPlan() *ckexec.RowPlan[OrdersSelectRow] {
	return ckexec.Bind[OrdersSelectRow](func(b *ckexec.Binder[OrdersSelectRow], r *OrdersSelectRow) {
		b.Bind(orders.ID, &r.ID)
		b.Bind(orders.Quantity, &r.Quantity)
		b.Bind(orders.Amount, &r.Amount)
		b.Bind(orders.CreatedAt, &r.CreatedAt)
		b.Bind(orders.Channel, &r.Channel)
		b.Bind(orders.ChannelUpper, &r.ChannelUpper)
	})
}

// OrdersBatchInserter wraps a ckexec.InsertBlock with typed ColWriter bindings
// and atomic row validation before appending to any column buffer.
type OrdersBatchInserter struct {
	block       *ckexec.InsertBlock
	mu          sync.Mutex
	colID       *ckexec.ColWriter[uint64]
	colQuantity *ckexec.ColWriter[uint32]
	colAmount   *ckexec.ColWriter[cktype.Decimal]
	colCreated  *ckexec.ColWriter[time.Time]
	colChannel  *ckexec.ColWriter[string]
}

// NewOrdersBatchInserter opens a typed InsertBlock for all writable columns or
// an explicit subset of columns (for example, omitting Quantity so ClickHouse
// applies DEFAULT 2).
func NewOrdersBatchInserter(ctx context.Context, bx ckexec.BatchExecutor, cols ...schema.InsertColumn) (*OrdersBatchInserter, error) {
	ib := query.InsertInto(orders)
	if len(cols) > 0 {
		ib = ib.Columns(cols...)
	}
	spec, err := ib.BatchSpec()
	if err != nil {
		return nil, err
	}
	block, err := ckexec.NewInsertBlock(ctx, bx, spec)
	if err != nil {
		return nil, err
	}
	inserter, err := NewOrdersBatchInserterFromBlock(block, spec)
	if err != nil {
		return nil, errors.Join(err, block.Close())
	}
	return inserter, nil
}

// NewOrdersBatchInserterFromBlock binds typed column writers to an existing InsertBlock.
func NewOrdersBatchInserterFromBlock(block *ckexec.InsertBlock, spec query.InsertSpec) (*OrdersBatchInserter, error) {
	if block == nil {
		return nil, errors.New("missing insert block")
	}
	included := make(map[string]bool, len(spec.Columns))
	for _, col := range spec.Columns {
		included[col.Name] = true
	}
	if !included[orders.ID.ColumnName()] {
		return nil, errors.New(`required column "id" is excluded from the batch`)
	}
	ins := &OrdersBatchInserter{block: block}
	var err error
	if ins.colID, err = block.Col(orders.ID); err != nil {
		return nil, err
	}
	if included[orders.Quantity.ColumnName()] {
		if ins.colQuantity, err = block.Col(orders.Quantity); err != nil {
			return nil, err
		}
	}
	if included[orders.Amount.ColumnName()] {
		if ins.colAmount, err = block.Col(orders.Amount); err != nil {
			return nil, err
		}
	}
	if included[orders.CreatedAt.ColumnName()] {
		if ins.colCreated, err = block.Col(orders.CreatedAt); err != nil {
			return nil, err
		}
	}
	if included[orders.Channel.ColumnName()] {
		if ins.colChannel, err = block.Col(orders.Channel); err != nil {
			return nil, err
		}
	}
	return ins, nil
}

func (b *OrdersBatchInserter) validateRow(row OrdersInsertRow) (uint32, error) {
	if b.colQuantity != nil {
		v, ok := row.Quantity.Get()
		if !ok {
			if row.Quantity.IsNull() {
				return 0, errors.New(`column "quantity": non-nullable column cannot be null`)
			}
			return 0, errors.New(`column "quantity" is unset; Native blocks require a value for each selected column`)
		}
		return v, nil
	}
	if !row.Quantity.IsUnset() {
		return 0, errors.New(`column "quantity" is excluded from the batch`)
	}
	return 0, nil
}

// Append validates row before mutating any column buffer, preserving row alignment.
func (b *OrdersBatchInserter) Append(row OrdersInsertRow) error {
	if b == nil || b.block == nil {
		return errors.New("missing insert block")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	qty, err := b.validateRow(row)
	if err != nil {
		return err
	}
	b.colID.Append(row.ID)
	if b.colQuantity != nil {
		b.colQuantity.Append(qty)
	}
	if b.colAmount != nil {
		b.colAmount.Append(row.Amount)
	}
	if b.colCreated != nil {
		b.colCreated.Append(row.CreatedAt)
	}
	if b.colChannel != nil {
		b.colChannel.Append(row.Channel)
	}
	return nil
}

// AppendRows validates every row up front so a bad row never leaves a partial batch.
func (b *OrdersBatchInserter) AppendRows(rows []OrdersInsertRow) error {
	if b == nil || b.block == nil {
		return errors.New("missing insert block")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	qtys := make([]uint32, len(rows))
	for i, row := range rows {
		qty, err := b.validateRow(row)
		if err != nil {
			return err
		}
		qtys[i] = qty
	}
	for i, row := range rows {
		b.colID.Append(row.ID)
		if b.colQuantity != nil {
			b.colQuantity.Append(qtys[i])
		}
		if b.colAmount != nil {
			b.colAmount.Append(row.Amount)
		}
		if b.colCreated != nil {
			b.colCreated.Append(row.CreatedAt)
		}
		if b.colChannel != nil {
			b.colChannel.Append(row.Channel)
		}
	}
	return nil
}

func (b *OrdersBatchInserter) Flush(ctx context.Context) error {
	if b == nil || b.block == nil {
		return errors.New("missing insert block")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.block.Flush(ctx)
}

func (b *OrdersBatchInserter) Reset() {
	if b == nil || b.block == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.block.Reset()
}

func (b *OrdersBatchInserter) Commit(ctx context.Context) error {
	if b == nil || b.block == nil {
		return errors.New("missing insert block")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.block.Commit(ctx)
}

func (b *OrdersBatchInserter) Abort(ctx context.Context) error {
	if b == nil || b.block == nil {
		return errors.New("missing insert block")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.block.Abort(ctx)
}

func (b *OrdersBatchInserter) Close() error {
	if b == nil || b.block == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.block.Close()
}

func (b *OrdersBatchInserter) Rows() int {
	if b == nil || b.block == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.block.Rows()
}
