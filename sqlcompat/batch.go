package sqlcompat

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"

	ckom "github.com/MunMunMiao/go-ckom"
)

type insertBatch struct {
	table   ckom.TableRef
	columns []string
}

func batchInsert(p statement) *insertBatch {
	i := skipTrivia(p.sql)
	word := func() string {
		i += skipTrivia(p.sql[i:])
		start := i
		i = wordEnd(p.sql, i)
		return p.sql[start:i]
	}
	take := func(c byte) bool {
		i += skipTrivia(p.sql[i:])
		if i == len(p.sql) || p.sql[i] != c {
			return false
		}
		i++
		return true
	}
	identifier := func() string {
		i += skipTrivia(p.sql[i:])
		if i < len(p.sql) && (p.sql[i] == '`' || p.sql[i] == '"') {
			start := i
			i += quotedEnd(p.sql[i:])
			if i <= start+1 || p.sql[i-1] != p.sql[start] {
				return ""
			}
			return p.sql[start+1 : i-1]
		}
		return word()
	}
	if !strings.EqualFold(word(), "INSERT") || !strings.EqualFold(word(), "INTO") {
		return nil
	}
	first := identifier()
	if ckom.ValidateIdentifier(first) != nil {
		return nil
	}
	target := &insertBatch{table: ckom.TableRef{Name: first}}
	if take('.') {
		target.table.Database, target.table.Name = first, identifier()
		if ckom.ValidateIdentifier(target.table.Name) != nil {
			return nil
		}
	}
	if take('(') {
		for {
			name := identifier()
			for take('.') {
				name += "." + identifier()
			}
			for part := range strings.SplitSeq(name, ".") {
				if ckom.ValidateIdentifier(part) != nil {
					return nil
				}
			}
			target.columns = append(target.columns, name)
			if !take(',') {
				break
			}
		}
		if !take(')') {
			return nil
		}
	}
	if !strings.EqualFold(word(), "VALUES") || !take('(') || len(p.placeholders) == 0 ||
		len(target.columns) != 0 && len(target.columns) != len(p.placeholders) {
		return nil
	}
	for pos, token := range p.placeholders {
		if pos != 0 && !take(',') {
			return nil
		}
		i += skipTrivia(p.sql[i:])
		if i != token.start {
			return nil
		}
		i = token.end
	}
	if !take(')') || i+skipTrivia(p.sql[i:]) != len(p.sql) {
		return nil
	}
	return target
}

type batchTx struct {
	conn   *conn
	ctx    context.Context
	batch  *ckom.BatchWriter
	sql    string
	row    []any
	done   bool
	cancel context.CancelFunc
}

func (tx *batchTx) Commit() error   { return tx.finish(true) }
func (tx *batchTx) Rollback() error { return tx.finish(false) }

func (tx *batchTx) finish(commit bool) error {
	c := tx.conn
	c.txMu.Lock()
	defer c.txMu.Unlock()
	return tx.finishLocked(commit)
}

func (tx *batchTx) finishLocked(commit bool) error {
	if tx.done {
		return ErrClosed
	}
	tx.done, tx.conn.tx = true, nil
	clear(tx.row)
	if tx.cancel != nil {
		defer tx.cancel()
	}
	if tx.batch == nil {
		if commit {
			return tx.ctx.Err()
		}
		return nil
	}
	if commit {
		// Commit may have sent rows, so never let database/sql replay it.
		err := tx.batch.Send(tx.ctx)
		return suppressBadConn(tx.conn.operationError(tx.ctx, err))
	}
	return tx.batch.Abort(context.WithoutCancel(tx.ctx))
}

func (tx *batchTx) append(ctx context.Context, s *stmt, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := tx.ctx.Err(); err != nil {
		return nil, err
	}
	if s.insert == nil || tx.batch != nil && tx.sql != s.statement.sql {
		return nil, ErrTransactionsUnsupported
	}
	defer func() { clear(tx.row) }()
	if err := tx.bind(s.statement, args); err != nil {
		return nil, err
	}
	if tx.batch == nil {
		batchCtx, cancel := context.WithCancel(tx.ctx)
		stop := context.AfterFunc(ctx, cancel)
		batch, err := tx.conn.connector.client.PrepareNativeBatch(batchCtx, s.insert.table, s.insert.columns, tx.conn.connector.options.execOpts...)
		if !stop() || ctx.Err() != nil {
			if batch != nil {
				_ = batch.Abort(context.WithoutCancel(tx.ctx))
			}
			cancel()
			return nil, ctx.Err()
		}
		if err != nil {
			cancel()
			return nil, suppressBadConn(tx.conn.operationError(ctx, err))
		}
		tx.batch, tx.sql, tx.cancel = batch, s.statement.sql, cancel
	}
	if err := tx.batch.AppendRow(tx.row...); err != nil {
		return nil, err
	}
	return batchResult{}, nil
}

func (tx *batchTx) bind(p statement, args []driver.NamedValue) error {
	tokens := p.placeholders
	if cap(tx.row) < len(tokens) {
		tx.row = make([]any, len(tokens))
	}
	tx.row = tx.row[:len(tokens)]
	// The normal positional path needs no maps, clones or parameter SQL.
	if len(args) == len(tokens) {
		allPositional := true
		for i, token := range tokens {
			if token.position != i+1 || args[i].Name != "" {
				allPositional = false
				break
			}
			tx.row[i] = args[i].Value
		}
		if allPositional {
			return nil
		}
	}
	named := make(map[string]int)
	for i, arg := range args {
		if arg.Name == "" {
			continue
		}
		if _, ok := named[arg.Name]; ok {
			return fmt.Errorf("sqlcompat: duplicate argument %q", arg.Name)
		}
		named[arg.Name] = i
	}
	used := make([]bool, len(args))
	for i, token := range tokens {
		index, err := argumentIndex(token, args, named)
		if err != nil {
			return err
		}
		used[index], tx.row[i] = true, args[index].Value
		if typ := p.explicit[token.name]; typ.Valid() {
			value, err := typ.ConvertNativeParameter(args[index].Value)
			if err != nil {
				return fmt.Errorf("sqlcompat: invalid argument %q: %w", token.name, ErrUnsupportedValue)
			}
			tx.row[i] = value
		}
	}
	for i, ok := range used {
		if !ok {
			if args[i].Name != "" {
				return fmt.Errorf("sqlcompat: unused argument %q", args[i].Name)
			}
			return fmt.Errorf("sqlcompat: unused positional argument %d", i+1)
		}
	}
	return nil
}

type batchResult struct{}

func (batchResult) LastInsertId() (int64, error) {
	return 0, fmt.Errorf("sqlcompat: LastInsertId: %w", errors.ErrUnsupported)
}
func (batchResult) RowsAffected() (int64, error) { return 1, nil }
