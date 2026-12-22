package ckom

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/httpch"
	"github.com/MunMunMiao/go-ckom/internal/ir"
	"github.com/MunMunMiao/go-ckom/internal/nativeblock"
	"github.com/MunMunMiao/go-ckom/internal/pool"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
	"github.com/MunMunMiao/go-ckom/internal/tcp"
	"github.com/MunMunMiao/go-ckom/internal/wire"
)

type InsertTarget interface {
	tableTarget() (TableRef, error)
}

type Assignment struct {
	column WriteColumn
	cell   ir.InsertCell
}

func Value[T any](col WritableCol[T], value T) Assignment {
	return assignment(col, value, ir.CellValue)
}
func DefaultValue[T any](col WritableCol[T], value cktype.Option[T]) Assignment {
	return defaultAssignment(col, value)
}
func EphemeralValue[T any](col EphemeralCol[T], value T) Assignment {
	return assignment(col, value, ir.CellValue)
}
func EphemeralDefaultValue[T any](col EphemeralCol[T], value cktype.Option[T]) Assignment {
	return defaultAssignment(col, value)
}

func defaultAssignment[T any](col WriteColumn, value cktype.Option[T]) Assignment {
	if v, ok := value.Get(); ok {
		return assignment(col, v, ir.CellValue)
	}
	if value.IsNull() {
		return assignment(col, nil, ir.CellNull)
	}
	return assignment(col, nil, ir.CellDefault)
}

func assignment(col WriteColumn, value any, state ir.InsertCellState) Assignment {
	return Assignment{col, ir.InsertCell{State: state, Value: normalizeIRValue(col.TypeInfo().desc, value)}}
}

type insertChunk struct {
	prev *insertChunk
	rows [][]Assignment
}

type InsertBuilder[E Engine] struct {
	table    Table[E]
	columns  []WriteColumn
	settings []Setting
	tail     *insertChunk
	length   int
}

func Insert[E Engine](table Table[E]) InsertBuilder[E] { return InsertBuilder[E]{table: table} }

func (b InsertBuilder[E]) Columns(cols ...WriteColumn) InsertBuilder[E] {
	b.columns = slices.Clone(cols)
	return b
}

func (b InsertBuilder[E]) Values(row ...Assignment) InsertBuilder[E] {
	rows := [][]Assignment{slices.Clone(row)}
	prev := b.tail
	if prev != nil && len(prev.rows) < 32 {
		rows = slices.Concat(prev.rows, rows)
		prev = prev.prev
	}
	b.tail = &insertChunk{prev, rows}
	b.length++
	return b
}

func (b InsertBuilder[E]) ValuesRows(rows ...[]Assignment) InsertBuilder[E] {
	for _, row := range rows {
		b = b.Values(row...)
	}
	return b
}

func (b InsertBuilder[E]) Settings(settings ...Setting) InsertBuilder[E] {
	b.settings = slices.Concat(b.settings, settings)
	return b
}

func configuredSQL(opts []ToSQLOption) sqlOptions {
	var o sqlOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

func insertSettings(data []Setting) (Settings, error) {
	out := make(Settings, len(data))
	for _, s := range data {
		if s.Expr != nil {
			return nil, invalidConfig("insert settings require scalar values")
		}
		out[s.Key] = s.Value
	}
	return mergeSettingLayers(out)
}

func insertCompiled(q ir.CompiledQuery, err error, o sqlOptions, settings Settings) (CompiledQuery, error) {
	if err != nil {
		return CompiledQuery{}, validationError("insert", err)
	}
	out := wrapCompiledQuery(q)
	for key, value := range settings {
		if out.ForcedSettings == nil {
			out.ForcedSettings = make(Settings)
		}
		if _, forced := out.ForcedSettings[key]; !forced {
			out.ForcedSettings[key] = value
		}
	}
	if o.pretty {
		out.Statement = prettySQL(out.Statement)
	}
	return out, nil
}

func (b InsertBuilder[E]) ToSQL(opts ...ToSQLOption) (CompiledQuery, error) {
	o := configuredSQL(opts)
	table, err := b.table.irTable()
	if err = cmp.Or(o.err, err); err != nil {
		return CompiledQuery{}, validationError("insert", err)
	}
	settings, err := insertSettings(b.settings)
	if err != nil {
		return CompiledQuery{}, err
	}
	ordered := make([][]Assignment, b.length)
	count := len(ordered)
	for chunk := b.tail; chunk != nil; chunk = chunk.prev {
		count -= len(chunk.rows)
		copy(ordered[count:], chunk.rows)
	}
	cols := b.columns
	if len(cols) == 0 && len(ordered) != 0 {
		cols = make([]WriteColumn, len(ordered[0]))
		for i, a := range ordered[0] {
			cols[i] = a.column
		}
	}
	names, err := writeColumnNames(table, cols)
	if err != nil {
		return CompiledQuery{}, err
	}
	indices := make(map[string]int, len(names))
	for i, name := range names {
		indices[name] = i
	}
	required := make([]bool, len(names))
	for _, col := range table.Columns {
		if pos, ok := indices[col.Name]; ok {
			required[pos] = col.RequiredForInsert()
		}
	}
	rows := make([][]ir.InsertCell, len(ordered))
	for i, row := range ordered {
		cells := make([]ir.InsertCell, len(cols))
		seen := make([]bool, len(cols))
		for _, a := range row {
			if err := validateWriteColumn(table, a.column); err != nil {
				return CompiledQuery{}, err
			}
			pos, exists := indices[a.column.Name()]
			if !exists || seen[pos] {
				return CompiledQuery{}, invalidConfig("unexpected or duplicate insert assignment")
			}
			seen[pos], cells[pos] = true, a.cell
		}
		for pos, ok := range seen {
			if required[pos] && !ok {
				return CompiledQuery{}, validationError("insert", fmt.Errorf("row %d is missing required insert column %q", i, names[pos]))
			}
		}
		rows[i] = cells
	}
	o.compiler.CallerSettings = slices.DeleteFunc(o.compiler.CallerSettings, func(s ir.Setting) bool {
		return s.Key == "input_format_values_interpret_expressions" || s.Key == "input_format_values_deduce_templates_of_expressions"
	})
	q, err := ir.NewCompiler(o.compiler).CompileInsertValues(&ir.InsertValuesPlan{Table: &table, Columns: names, Rows: rows})
	return insertCompiled(q, err, o, settings)
}

func (b InsertBuilder[E]) Exec(ctx context.Context, runner Runner, opts ...ExecOption) error {
	return executeInsert(ctx, runner, b.ToSQL, opts)
}

func validateWriteColumn(table ir.TableDef, col WriteColumn) error {
	if isNil(col) {
		return invalidConfig("missing writable column")
	}
	return validateWriteState(table, col.columnStateValue())
}

func validateWriteState(table ir.TableDef, state columnState) error {
	if state.err != nil || state.keyErr != nil || (state.owner != 0 && state.owner != table.SourceID) {
		return invalidConfig("writable column does not belong to the target table")
	}
	for _, c := range table.Columns {
		if c.Name == state.def.Name && c.Type.Equal(state.def.Type) && c.Role == state.def.Role &&
			c.Role != ir.ColumnAlias && c.Role != ir.ColumnMaterialized {
			return nil
		}
	}
	return invalidConfig("unknown writable column for target table")
}

func writeColumnNames(table ir.TableDef, cols []WriteColumn) ([]string, error) {
	names := make([]string, len(cols))
	seen := make(map[string]bool, len(cols))
	for i, col := range cols {
		if err := validateWriteColumn(table, col); err != nil {
			return nil, err
		}
		name := col.Name()
		if seen[name] {
			return nil, invalidConfig("duplicate writable column")
		}
		names[i], seen[name] = name, true
	}
	return names, nil
}

type InsertSelectBuilder struct {
	table     AnyTable
	query     AnyQuery
	columns   []WriteColumn
	targetMap map[string]string
	settings  []Setting
}

func InsertFromSelect[E Engine](table Table[E], q AnyQuery, cols ...WriteColumn) InsertSelectBuilder {
	return InsertSelectBuilder{table: table, query: q, columns: slices.Clone(cols)}
}

func (b InsertSelectBuilder) TargetMap(mapping map[string]string) InsertSelectBuilder {
	b.targetMap = maps.Clone(mapping)
	return b
}

func (b InsertSelectBuilder) Settings(settings ...Setting) InsertSelectBuilder {
	b.settings = slices.Concat(b.settings, settings)
	return b
}

func (b InsertSelectBuilder) ToSQL(opts ...ToSQLOption) (CompiledQuery, error) {
	o := configuredSQL(opts)
	table, err := tableDefinition(b.table)
	if err = cmp.Or(o.err, err); err != nil {
		return CompiledQuery{}, validationError("insert select", err)
	}
	plan, err := planOf(b.query)
	if err != nil {
		return CompiledQuery{}, validationError("insert select", err)
	}
	columns, err := writeColumnNames(table, b.columns)
	if err != nil {
		return CompiledQuery{}, err
	}
	settings, err := insertSettings(b.settings)
	if err != nil {
		return CompiledQuery{}, err
	}
	q, err := ir.NewCompiler(o.compiler).CompileInsertFromSelect(&ir.InsertFromSelectPlan{
		Table: &table, Select: plan, TargetColumns: columns, TargetMap: b.targetMap,
	})
	return insertCompiled(q, err, o, settings)
}

func (b InsertSelectBuilder) Exec(ctx context.Context, runner Runner, opts ...ExecOption) error {
	return executeInsert(ctx, runner, b.ToSQL, opts)
}

func runnerAPI(runner Runner) (runtimeAPI, error) {
	if isNil(runner) || runner.runtimeState().root == nil {
		return runtimeAPI{}, invalidConfig("missing ClickHouse runner")
	}
	return runner.runtimeState(), nil
}

func executeInsert(ctx context.Context, runner Runner, compile func(...ToSQLOption) (CompiledQuery, error), opts []ExecOption) error {
	r, err := runnerAPI(runner)
	if err != nil {
		return err
	}
	o := executionOptions(opts)
	settings, err := r.compilerSettings(o.request.Settings)
	if err != nil {
		return err
	}
	q, err := compile(settings)
	if err != nil {
		return err
	}
	if err := r.addRequestParams(&q, o); err != nil {
		return err
	}
	if q.Body != "" && strings.HasSuffix(q.Statement, " FORMAT Values") {
		if o.request.Format != "" && o.request.Format != "Values" {
			return invalidConfig("insert format conflicts with VALUES")
		}
		o.request.Format = "Values"
	}
	req, err := r.request(ctx, o, q, "insert")
	if err != nil {
		return err
	}
	return r.commandRequest(ctx, req)
}

func (r runtimeAPI) compilerSettings(request Settings) (ToSQLOption, error) {
	var defaults Settings
	if r.session != nil {
		defaults = r.session.settings
	}
	if len(r.root.client.cfg.Settings)+len(defaults)+len(r.settings)+len(request) == 0 {
		return nil, nil
	}
	settings, err := mergeSettingLayers(r.root.client.cfg.Settings, defaults, r.settings, request)
	if err != nil {
		return nil, err
	}
	caller := make([]Setting, 0, len(settings))
	for _, key := range slices.Sorted(maps.Keys(settings)) {
		caller = append(caller, SettingKV(key, settings[key]))
	}
	return WithCompilerSettings(caller...), nil
}

func (r runtimeAPI) addRequestParams(q *CompiledQuery, opts execOptions) error {
	if len(opts.request.Params) == 0 && (r.session == nil || len(r.session.params) == 0) {
		return nil
	}
	extra, err := r.rawCompiled("SELECT 1", opts)
	if err != nil {
		return err
	}
	if q.Params == nil {
		q.Params, q.ParamTypes, q.HTTPParams = extra.Params, extra.ParamTypes, extra.HTTPParams
	} else {
		maps.Copy(q.Params, extra.Params)
		maps.Copy(q.ParamTypes, extra.ParamTypes)
		maps.Copy(q.HTTPParams, extra.HTTPParams)
	}
	return nil
}

func InsertJSONEachRow(ctx context.Context, runner Runner, target InsertTarget, rows []map[string]any, opts ...ExecOption) error {
	return InsertJSONEachRowSeq(ctx, runner, target, slices.Values(rows), opts...)
}

func InsertJSONEachRowSeq(ctx context.Context, runner Runner, target InsertTarget, rows iter.Seq[map[string]any], opts ...ExecOption) error {
	var stream iter.Seq2[map[string]any, error]
	if rows != nil {
		stream = func(yield func(map[string]any, error) bool) {
			for row := range rows {
				if !yield(row, nil) {
					return
				}
			}
		}
	}
	return InsertJSONEachRowStream(ctx, runner, target, stream, opts...)
}

func InsertJSONEachRowStream(ctx context.Context, runner Runner, target InsertTarget, rows iter.Seq2[map[string]any, error], opts ...ExecOption) (err error) {
	o := executionOptions(opts)
	if o.sourceCloser != nil {
		defer func() {
			if err != nil {
				go func() { _ = o.sourceCloser.Close() }()
				return
			}
			if closeErr := o.sourceCloser.Close(); closeErr != nil {
				err = closeErr
			}
		}()
	}
	r, err := runnerAPI(runner)
	if err != nil {
		return err
	}
	ref, table, err := insertTargetDef(target)
	if err != nil {
		return err
	}
	if rows == nil {
		return invalidConfig("missing JSONEachRow source")
	}
	encoder := ir.NewJSONEachRowEncoder(table, ref.Database, ref.Name)
	qualified, err := quoteTable(ref)
	if err != nil {
		return validationError("insert", err)
	}
	q := CompiledQuery{Statement: "INSERT INTO " + qualified + " FORMAT JSONEachRow", Metadata: QueryMetadata{TableName: ref.Name}}
	if table == nil {
		q.DefaultSettings = Settings{"date_time_input_format": "best_effort"}
	}
	if err := r.addRequestParams(&q, o); err != nil {
		return err
	}
	if o.request.Format != "" && o.request.Format != "JSONEachRow" {
		return invalidConfig("insert format conflicts with JSONEachRow")
	}
	o.request.Format = "JSONEachRow"
	req, err := r.request(ctx, o, q, "insert")
	if err != nil {
		return err
	}

	next, stop := iter.Pull2(rows)
	stopSource := func() {
		defer func() { _ = recover() }()
		stop()
	}
	first := pool.Buffer()
	ok, err := func() (ok bool, err error) {
		defer func() {
			if recover() != nil {
				stopSource()
				err = invalidConfig("JSONEachRow source panicked")
			}
		}()
		row, sourceErr, ok := next()
		if !ok {
			stopSource()
			return false, nil
		}
		if sourceErr != nil {
			go stopSource()
			return false, sourceErr
		}
		err = encoder.Encode(first, row)
		if err != nil {
			go stopSource()
			return false, validationError("insert", err)
		}
		return true, nil
	}()
	if err != nil || !ok {
		pool.PutBuffer(first)
		return err
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	failure := make(chan error, 1)
	start := func() {
		go func() {
			defer stopSource()
			defer pool.PutBuffer(first)
			produceErr := error(nil)
			defer func() {
				if recover() != nil {
					produceErr = invalidConfig("JSONEachRow source panicked")
				}
				failure <- produceErr
				_ = writer.CloseWithError(produceErr)
			}()
			if _, produceErr = first.WriteTo(writer); produceErr != nil {
				return
			}
			for {
				row, sourceErr, ok := next()
				if !ok {
					return
				}
				if sourceErr != nil {
					produceErr = sourceErr
					return
				}
				first.Reset()
				encodeErr := encoder.Encode(first, row)
				if encodeErr != nil {
					produceErr = validationError("insert", encodeErr)
					return
				}
				if _, produceErr = first.WriteTo(writer); produceErr != nil {
					return
				}
			}
		}()
	}
	body := &lazyInsertBody{PipeReader: reader, start: start}
	req.Source = body
	_, err = r.executeCommand(ctx, req)
	body.once.Do(func() {
		pool.PutBuffer(first)
		go stopSource()
	})
	select {
	case e := <-failure:
		if err == nil || !errors.Is(e, io.ErrClosedPipe) && errors.Is(err, e) {
			return cmp.Or(e, err)
		}
	default:
	}
	return err
}

type lazyInsertBody struct {
	*io.PipeReader
	start func()
	once  sync.Once
}

func (b *lazyInsertBody) Read(dst []byte) (int, error) {
	b.once.Do(b.start)
	return b.PipeReader.Read(dst)
}

func quoteTable(ref TableRef) (string, error) {
	if ref.Database == "" {
		return sqllex.QuoteQualified(ref.Name)
	}
	return sqllex.QuoteQualified(ref.Database, ref.Name)
}

type BatchWriter struct {
	mu          sync.Mutex
	table       ir.TableDef
	columns     []nativeblock.NamedColumn
	types       []chtype.TypeDesc
	layout      *defaultBatch
	buffer      *[]nativeblock.NamedColumn
	runtime     runtimeAPI
	req         TransportRequest
	finish      func()
	observation *observation
	backend     batchBackend
	generation  uint64
	sentRows    uint64
	convert     bool
	busy        bool
	busyRows    int
	cancel      context.CancelFunc
	closed      bool
	err         error
}

type batchBackend interface {
	flush(context.Context, *nativeblock.Block) error
	send(context.Context) error
	abort(context.Context) error
}

func Batch[E Engine](ctx context.Context, runner Runner, table Table[E], cols ...WriteColumn) (*BatchWriter, error) {
	r, err := runnerAPI(runner)
	if err != nil {
		return nil, err
	}
	d, err := table.irTable()
	if err != nil {
		return nil, validationError("batch", err)
	}
	if len(cols) == 0 && table.batch != nil {
		plan := table.batch
		plan.once.Do(func() {
			plan.layout, plan.err = compileBatchLayout(d, table.columns, nil)
		})
		if plan.err != nil {
			return nil, plan.err
		}
		return plan.layout.writer(ctx, r, d, plan)
	}
	layout, err := compileBatchLayout(d, table.columns, cols)
	if err != nil {
		return nil, err
	}
	return layout.writer(ctx, r, d, nil)
}

type batchLayout struct {
	sql   string
	names []string
	types []chtype.TypeDesc
}

type defaultBatch struct {
	once   sync.Once
	layout batchLayout
	err    error
	idle   sync.Pool
}

func compileBatchLayout(d ir.TableDef, all []AnyColumn, cols []WriteColumn) (batchLayout, error) {
	if len(cols) == 0 {
		for _, col := range all {
			if writable, ok := col.(WriteColumn); ok {
				cols = append(cols, writable)
			}
		}
	}
	names, err := writeColumnNames(d, cols)
	if err != nil {
		return batchLayout{}, err
	}
	if len(names) == 0 {
		return batchLayout{}, invalidConfig("batch has no writable columns")
	}
	for _, col := range d.Columns {
		if col.RequiredOnInsert && !slices.Contains(names, col.Name) {
			return batchLayout{}, invalidConfig("batch omits a required column")
		}
	}
	qualified, err := quoteTable(TableRef{Database: d.Database, Name: d.Name})
	if err != nil {
		return batchLayout{}, validationError("batch", err)
	}
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i], err = sqllex.QuoteIdentifier(name)
		if err != nil {
			return batchLayout{}, validationError("batch", err)
		}
	}
	layout := batchLayout{
		sql:   "INSERT INTO " + qualified + " (" + strings.Join(quoted, ", ") + ")",
		names: names, types: make([]chtype.TypeDesc, len(cols)),
	}
	for i, c := range cols {
		layout.types[i] = c.TypeInfo().desc
	}
	return layout, nil
}

func (l batchLayout) writer(ctx context.Context, r runtimeAPI, d ir.TableDef, plan *defaultBatch) (*BatchWriter, error) {
	req, err := r.request(ctx, execOptions{}, CompiledQuery{Statement: l.sql, Metadata: QueryMetadata{TableName: d.Name}}, "insert")
	if err != nil {
		return nil, err
	}
	req.Format = "Native"
	b := &BatchWriter{table: d, runtime: r, req: req, types: l.types, layout: plan}
	if plan != nil {
		if cached := plan.idle.Get(); cached != nil {
			b.columns = *cached.(*[]nativeblock.NamedColumn)
			b.buffer = cached.(*[]nativeblock.NamedColumn)
			return b, nil
		}
	}
	b.columns = make([]nativeblock.NamedColumn, len(l.names))
	for i, name := range l.names {
		c, err := nativeblock.InferColumnDesc(l.types[i])
		if err != nil {
			return nil, validationError("batch", err)
		}
		b.columns[i] = nativeblock.NamedColumn{Name: name, Column: c}
	}
	if plan != nil {
		b.buffer = new(b.columns)
	}
	return b, nil
}

func (b *BatchWriter) AppendRow(values ...any) error {
	if b == nil {
		return invalidConfig("missing batch")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.writable(); err != nil {
		return err
	}
	n, err := b.alignedRows()
	if err != nil {
		return err
	}
	if len(values) != len(b.columns) {
		return invalidConfig("incorrect batch row width")
	}
	for i, value := range values {
		col := b.columns[i].Column
		value = normalizeIRValue(b.types[i], value)
		err := col.AppendAny(value)
		if err != nil && b.convert && value != nil {
			if converted, ok := batchScalar(b.types[i], value); ok {
				err = col.AppendAny(converted)
			}
		}
		if err != nil {
			for _, appended := range b.columns[:i+1] {
				nativeblock.Truncate(appended.Column, n)
			}
			return validationError("batch append row", fmt.Errorf("nativeblock: tuple field %d: %w", i, err))
		}
	}
	return nil
}

// SupportsNativeBatch reports whether the client can discover an INSERT schema over Native TCP.
func (c *Client) SupportsNativeBatch() bool {
	if c == nil || c.root == nil {
		return false
	}
	_, ok := c.transport().(*nativeTransport)
	return ok
}

// PrepareNativeBatch opens a Native INSERT and uses the column schema returned by ClickHouse.
// Call Send to write the buffered rows or Abort to discard them. An empty column list
// uses ClickHouse's default insertable columns.
func (c *Client) PrepareNativeBatch(ctx context.Context, table TableRef, columns []string, opts ...ExecOption) (*BatchWriter, error) {
	if !c.SupportsNativeBatch() {
		return nil, invalidConfig("Native TCP batch preparation is unavailable")
	}
	qualified, err := quoteTable(table)
	if err != nil {
		return nil, validationError("batch", err)
	}
	stmt := "INSERT INTO " + qualified
	if len(columns) != 0 {
		quoted := make([]string, len(columns))
		for i, name := range columns {
			quoted[i], err = quoteColumnPath(name)
			if err != nil {
				return nil, validationError("batch", err)
			}
		}
		stmt += " (" + strings.Join(quoted, ", ") + ")"
	}
	q := CompiledQuery{Statement: stmt, Metadata: QueryMetadata{TableName: table.Name}}
	o := executionOptions(opts)
	if o.request.Format != "" && o.request.Format != "Native" {
		return nil, invalidConfig("insert format conflicts with Native batch")
	}
	o.request.Format = "Native"
	if err := c.addRequestParams(&q, o); err != nil {
		return nil, err
	}
	req, err := c.request(ctx, o, q, "insert")
	if err != nil {
		return nil, err
	}
	opCtx, done, obs, err := c.begin(ctx, &req)
	if err != nil {
		return nil, err
	}
	tr := c.transport().(*nativeTransport)
	batch, err := tr.tr.PrepareBatch(opCtx, nativeRequest(req))
	if err != nil {
		err = runtimeError(opCtx, req, tr.transportError(err), ExecutionStateUnknown)
		obs.end(0, false, QueryStatistics{}, err)
		done()
		return nil, err
	}
	b := &BatchWriter{
		runtime: c.runtimeAPI, req: req, finish: done, observation: obs,
		backend: &tcpBatch{batch: batch, transport: tr}, columns: batch.Columns(), convert: true,
	}
	for _, col := range b.columns {
		typ, err := chtype.Parse(col.Column.Type())
		if err != nil {
			_ = b.Abort(ctx)
			return nil, validationError("batch", err)
		}
		b.types = append(b.types, typ)
	}
	return b, nil
}

func quoteColumnPath(name string) (string, error) {
	if err := sqllex.ValidatePath(name); err != nil {
		return "", err
	}
	return sqllex.QuoteBacktick(name)
}

func batchScalar(typ chtype.TypeDesc, value any) (any, bool) {
	typ = chtype.UnwrapValueType(typ)
	if text, ok := value.(string); ok && typ.Kind() == chtype.DateTime {
		v, err := parseInstant(text, TypeInfo{typ})
		return v, err == nil
	}
	v, err := chtype.ConvertScalar(typ, value)
	return v, err == nil
}

func (b *BatchWriter) alignedRows() (int, error) {
	if len(b.columns) == 0 {
		return 0, invalidConfig("batch has no columns")
	}
	n := b.columns[0].Column.Rows()
	for _, col := range b.columns[1:] {
		if col.Column.Rows() != n {
			return 0, invalidConfig("batch columns have different lengths")
		}
	}
	return n, nil
}

func AppendColumn[T any](b *BatchWriter, col WritableCol[T], values []T) error {
	return appendBatchColumn(b, col, values)
}
func AppendEphemeralColumn[T any](b *BatchWriter, col EphemeralCol[T], values []T) error {
	return appendBatchColumn(b, col, values)
}
func AppendDefaultColumn[T any](b *BatchWriter, col WritableCol[T], values []cktype.Option[T]) error {
	return appendBatchColumn(b, col, values)
}

func appendBatchColumn[T any](b *BatchWriter, col WriteColumn, values []T) error {
	if b == nil {
		return invalidConfig("missing batch")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	index, err := b.columnIndex(col)
	if err != nil {
		return err
	}
	return batchAppend(b, index, values)
}

func (b *BatchWriter) columnIndex(col WriteColumn) (int, error) {
	if isNil(col) {
		return -1, invalidConfig("missing writable column")
	}
	return b.columnStateIndex(col.columnStateValue())
}

func (b *BatchWriter) columnStateIndex(state columnState) (int, error) {
	if err := b.writable(); err != nil {
		return -1, err
	}
	if err := validateWriteState(b.table, state); err != nil {
		return -1, err
	}
	i := slices.IndexFunc(b.columns, func(c nativeblock.NamedColumn) bool { return c.Name == state.def.Name })
	if i < 0 {
		return -1, invalidConfig("column was excluded from the batch")
	}
	return i, nil
}

func batchAppend[T any](b *BatchWriter, index int, values []T) error {
	col := b.columns[index].Column
	start := col.Rows()
	var err error
	switch dst := col.(type) {
	case interface{ AppendSlice([]T) }:
		dst.AppendSlice(values)
		return nil
	case *nativeblock.ColString:
		if src, ok := any(values).([]string); ok {
			return batchBulkError(dst.AppendStrings(src))
		}
	case *nativeblock.ColArray:
		if src, ok := any(values).([][]byte); ok {
			if _, _, direct := dst.ByteValues(); direct {
				return batchBulkError(dst.AppendByteSlices(src))
			}
		}
	case interface{ AppendTimes([]time.Time) error }:
		if src, ok := any(values).([]time.Time); ok {
			return batchBulkError(dst.AppendTimes(src))
		}
	case interface{ AppendDecimals([]cktype.Decimal) error }:
		if src, ok := any(values).([]cktype.Decimal); ok {
			return batchBulkError(dst.AppendDecimals(src))
		}
	}
	typ := b.types[index]
	for _, v := range values {
		if value, ok := any(v).(interface{ IsUnset() bool }); ok && value.IsUnset() {
			err = errors.New("Native blocks require a value or NULL for each selected column")
		} else {
			err = col.AppendAny(normalizeIRValue(typ, v))
		}
		if err != nil {
			nativeblock.Truncate(col, start)
			return validationError("batch append column", err)
		}
	}
	return nil
}

func batchBulkError(err error) error {
	if err != nil {
		return validationError("batch append column", err)
	}
	return nil
}

func (b *BatchWriter) Rows() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed || len(b.columns) == 0 {
		return 0
	}
	if b.busy {
		return b.busyRows
	}
	n := b.columns[0].Column.Rows()
	for _, c := range b.columns[1:] {
		n = min(n, c.Column.Rows())
	}
	return n
}

func (b *BatchWriter) writable() error {
	if b.closed {
		return invalidConfig("batch is closed")
	}
	if b.busy {
		return invalidConfig("batch operation is in progress")
	}
	return nil
}

func (b *BatchWriter) Flush(ctx context.Context) error { return b.run(ctx, false) }
func (b *BatchWriter) Send(ctx context.Context) error  { return b.run(ctx, true) }

func (b *BatchWriter) run(ctx context.Context, send bool) error {
	if b == nil {
		return invalidConfig("missing batch")
	}
	if ctx == nil {
		return invalidConfig("missing context")
	}
	b.mu.Lock()
	var cleanup batchCleanup
	defer func() {
		b.mu.Unlock()
		cleanup.run(context.Background(), nil)
	}()
	if b.closed && send {
		return b.err
	}
	if err := b.writable(); err != nil {
		if b.closed {
			return cmp.Or(b.err, err)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		state := ExecutionStateNotSent
		if b.backend != nil || b.sentRows > 0 {
			state = ExecutionStateUnknown
		}
		err = runtimeError(ctx, b.req, err, state)
		cleanup = b.complete(err, true)
		return err
	}
	n, err := b.alignedRows()
	if err != nil {
		if send {
			cleanup = b.complete(err, true)
		}
		return err
	}
	if n == 0 && (!send || b.backend == nil) {
		if send {
			cleanup = b.complete(nil, false)
		}
		return nil
	}

	opCtx, cancel := context.WithCancel(ctx)
	b.busy, b.busyRows, b.cancel = true, n, cancel
	defer func() {
		b.busy, b.busyRows, b.cancel = false, 0, nil
		if cancel != nil {
			cancel()
		}
	}()
	if b.backend == nil {
		err = b.start(opCtx, cancel)
		if b.finish != nil {
			cancel = nil // The first operation's context belongs to the open backend.
		}
	}
	if err == nil && !b.closed && n != 0 {
		err = b.flush(opCtx, n)
	}
	if err == nil && !b.closed && send {
		b.outsideLock(func() { err = b.backend.send(opCtx) })
		err = runtimeError(opCtx, b.req, err, ExecutionStateUnknown)
	}
	if b.closed {
		err = b.err
	}
	if err != nil || send {
		cleanup = b.complete(err, err != nil)
	}
	return err
}

// The busy operation owns the backend and buffers while the lock is released.
func (b *BatchWriter) outsideLock(run func()) {
	b.mu.Unlock()
	defer b.mu.Lock()
	run()
}

func (b *BatchWriter) start(ctx context.Context, cancel context.CancelFunc) error {
	req := b.req
	var (
		opCtx context.Context
		done  func()
		obs   *observation
		err   error
	)
	b.outsideLock(func() { opCtx, done, obs, err = b.runtime.begin(ctx, &req) })
	if err != nil {
		return err
	}
	b.req, b.observation = req, obs
	b.finish = func() {
		done()
		cancel()
	}
	if b.closed {
		return b.err
	}
	var backend batchBackend
	b.outsideLock(func() { backend, err = prepareBatch(opCtx, b.runtime.transport(), req, b.columns) })
	b.backend = backend
	return runtimeError(opCtx, req, err, ExecutionStateUnknown)
}

func (b *BatchWriter) flush(ctx context.Context, n int) error {
	block := nativeblock.Block{Rows: n, Columns: b.columns}
	if err := block.Validate(); err != nil {
		return validationError("batch flush", err)
	}
	var err error
	b.outsideLock(func() { err = b.backend.flush(ctx, &block) })
	if err != nil {
		return runtimeError(ctx, b.req, err, ExecutionStateUnknown)
	}
	b.sentRows += uint64(n)
	b.generation++
	b.busyRows = 0
	for _, col := range b.columns {
		col.Column.Reset()
	}
	return nil
}

type batchCleanup struct {
	backend     batchBackend
	req         TransportRequest
	finish      func()
	observation *observation
	sentRows    uint64
	err         error
}

func (b *BatchWriter) complete(err error, abort bool) batchCleanup {
	b.closed, b.err = true, err
	b.generation++
	cleanup := batchCleanup{req: b.req, finish: b.finish, observation: b.observation, sentRows: b.sentRows, err: err}
	if abort {
		cleanup.backend = b.backend
	}
	if !abort && b.buffer != nil && nativeblock.ReusableColumns(b.columns) {
		for _, col := range b.columns {
			col.Column.Reset()
		}
		b.layout.idle.Put(b.buffer)
	}
	b.buffer = nil
	b.columns, b.backend, b.finish, b.observation = nil, nil, nil, nil
	return cleanup
}

func (c batchCleanup) run(ctx context.Context, explicitAbort *BatchWriter) error {
	var err error
	if c.backend != nil {
		err = runtimeError(ctx, c.req, c.backend.abort(ctx), ExecutionStateUnknown)
		if err != nil && explicitAbort != nil {
			explicitAbort.mu.Lock()
			explicitAbort.err = err
			explicitAbort.mu.Unlock()
			c.err = err
		}
	}
	c.observation.end(c.sentRows, true, QueryStatistics{}, c.err)
	if c.finish != nil {
		c.finish()
	}
	return err
}

func (b *BatchWriter) Abort(ctx context.Context) error {
	if b == nil {
		return invalidConfig("missing batch")
	}
	var missing error
	if ctx == nil {
		missing = invalidConfig("missing context")
		ctx = context.Background()
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return missing
	}
	err := newError(ErrorKindAborted, ExecutionStateUnknown, "batch aborted", nil)
	if b.busy {
		b.closed, b.err = true, err
		cancel := b.cancel
		b.mu.Unlock()
		cancel()
		return missing
	}
	cleanup := b.complete(err, true)
	b.mu.Unlock()
	return cmp.Or(missing, cleanup.run(ctx, b))
}

func prepareBatch(ctx context.Context, transport Transport, req TransportRequest, columns []nativeblock.NamedColumn) (batchBackend, error) {
	switch tr := transport.(type) {
	case *RecordingTransport:
		if tr.inner == nil {
			return &wireBatch{transport: transport, req: req}, nil
		}
		return prepareRecordedBatch(ctx, tr, tr.inner, req, columns)
	case *recordingPin:
		return prepareRecordedBatch(ctx, tr.parent, tr.inner, req, columns)
	case *nativeTransport:
		if tr.lost != nil && tr.lost.Load() {
			return nil, sessionError(errPinnedConnectionLost.Error(), errPinnedConnectionLost)
		}
		batch, err := tr.tr.PrepareBatch(ctx, nativeRequest(req))
		if err != nil {
			return nil, tr.transportError(err)
		}
		sample := batch.Columns()
		if len(sample) != len(columns) {
			_ = batch.Abort()
			return nil, invalidConfig("native batch sample has different columns")
		}
		for i, col := range sample {
			want := columns[i]
			gotType, gotErr := ParseTypeInfo(col.Column.Type())
			wantType, wantErr := ParseTypeInfo(want.Column.Type())
			if col.Name != want.Name || gotErr != nil || wantErr != nil || !gotType.Equal(wantType) {
				_ = batch.Abort()
				return nil, invalidConfig("native batch sample differs from table definition")
			}
		}
		return &tcpBatch{batch: batch, transport: tr}, nil
	case *httpTransport:
		if req.endpointSet && len(tr.cfg.Endpoints) > 1 {
			pinned, _, err := tr.pin(req.endpoint)
			if err != nil {
				return nil, err
			}
			tr = pinned
		}
		return tr.batch(ctx, req), nil
	case interface {
		PrepareBatch(context.Context, TransportRequest, []TransportColumn) (TransportBatch, error)
	}:
		metadata := make([]TransportColumn, len(columns))
		for i, c := range columns {
			typ, _ := ParseTypeInfo(c.Column.Type())
			metadata[i] = TransportColumn{c.Name, typ}
		}
		batch, err := tr.PrepareBatch(ctx, req, metadata)
		if err != nil {
			if !isNil(batch) {
				_ = batch.Abort(context.Background())
			}
			return nil, err
		}
		if isNil(batch) {
			return nil, invalidConfig("transport returned no batch")
		}
		return &customBatch{batch}, nil
	default:
		return &wireBatch{transport: transport, req: req}, nil
	}
}

type recordingBatch struct {
	batchBackend
	parent *RecordingTransport
	record *RecordedRequest
	body   strings.Builder
}

func prepareRecordedBatch(ctx context.Context, parent *RecordingTransport, inner Transport, req TransportRequest, columns []nativeblock.NamedColumn) (batchBackend, error) {
	record := parent.record(req)
	backend, err := prepareBatch(ctx, inner, req, columns)
	if err != nil {
		return nil, err
	}
	return &recordingBatch{batchBackend: backend, parent: parent, record: record}, nil
}

func (b *recordingBatch) flush(ctx context.Context, block *nativeblock.Block) error {
	if err := block.EncodeTo(&b.body, nativeblock.RevisionHTTP); err != nil {
		return err
	}
	b.parent.mu.Lock()
	b.record.Body = b.body.String()
	b.parent.mu.Unlock()
	return b.batchBackend.flush(ctx, block)
}

type tcpBatch struct {
	batch     *tcp.Batch
	transport *nativeTransport
}

func (b *tcpBatch) flush(ctx context.Context, block *nativeblock.Block) error {
	return b.transport.transportError(b.batch.FlushBlock(ctx, block))
}
func (b *tcpBatch) send(ctx context.Context) error {
	return b.transport.transportError(b.batch.Send(ctx))
}
func (b *tcpBatch) abort(context.Context) error { return b.batch.Abort() }

type customBatch struct{ TransportBatch }

func (b *customBatch) flush(ctx context.Context, block *nativeblock.Block) error {
	out := make([][]any, len(block.Columns))
	for i, c := range block.Columns {
		out[i] = make([]any, block.Rows)
		for j := range block.Rows {
			out[i][j] = c.Column.RowAny(j)
		}
	}
	return b.Flush(ctx, out)
}
func (b *customBatch) send(ctx context.Context) error  { return b.Send(ctx) }
func (b *customBatch) abort(ctx context.Context) error { return b.Abort(ctx) }

type wireBatch struct {
	transport Transport
	req       TransportRequest
	body      *wire.Writer
}

func (b *wireBatch) flush(_ context.Context, block *nativeblock.Block) error {
	if b.body == nil {
		b.body = wire.NewWriter(nil, wire.WithMaxBufferLen(math.MaxInt))
		if err := b.body.Grow(min(block.Rows, 16384) * 48); err != nil {
			return err
		}
	}
	return block.EncodeUnsent(b.body, nativeblock.RevisionHTTP)
}

func (b *wireBatch) send(ctx context.Context) error {
	b.req.SQL = sqllex.NativeBatchSQL(b.req.SQL)
	b.req.Body = ""
	if b.body != nil {
		b.req.Body = nativeblock.ImmutableString(b.body.Bytes())
		// The transport can retain Body, so the staged bytes are never reused.
		b.body = nil
	}
	_, err := b.transport.Execute(ctx, b.req)
	return err
}

func (b *wireBatch) abort(context.Context) error {
	b.body = nil
	return nil
}

type batchBlock struct {
	block *nativeblock.Block
	ack   chan error
}
type httpBatch struct {
	input    chan batchBlock
	finished chan struct{}
	err      error
	cancel   context.CancelFunc
}

func (t *httpTransport) batch(ctx context.Context, r TransportRequest) *httpBatch {
	ctx, cancel := context.WithCancel(t.compressionContext(ctx, r))
	b := &httpBatch{input: make(chan batchBlock), finished: make(chan struct{}), cancel: cancel}
	q := t.request(r)
	req := httpch.InsertRequest{QueryRequest: q}
	go func() {
		defer close(b.finished)
		defer cancel()
		b.err = t.tr.InsertNativeStream(ctx, req, func(ctx context.Context, emit func(*nativeblock.Block) error) error {
			for {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case packet, ok := <-b.input:
					if !ok {
						return nil
					}
					err := emit(packet.block)
					packet.ack <- err
					if err != nil {
						return err
					}
				}
			}
		})
	}()
	return b
}
func (b *httpBatch) flush(ctx context.Context, block *nativeblock.Block) error {
	ack := make(chan error, 1)
	select {
	case b.input <- batchBlock{block, ack}:
	case <-b.finished:
		return cmp.Or(b.err, io.ErrClosedPipe)
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-ack:
		return err
	case <-b.finished:
		return cmp.Or(b.err, io.ErrClosedPipe)
	case <-ctx.Done():
		b.cancel()
		// The producer still owns the block until its encoder returns.
		select {
		case <-ack:
		case <-b.finished:
		}
		return ctx.Err()
	}
}
func (b *httpBatch) send(ctx context.Context) error {
	close(b.input)
	select {
	case <-b.finished:
		return b.err
	case <-ctx.Done():
		b.cancel()
		return ctx.Err()
	}
}
func (b *httpBatch) abort(context.Context) error { b.cancel(); return nil }
