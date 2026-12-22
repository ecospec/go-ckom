package ir

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
	"github.com/MunMunMiao/go-ckom/internal/sqllex"
)

type DDLCompiler struct{ compiler Compiler }

func NewDDLCompiler(config CompilerConfig) *DDLCompiler {
	return &DDLCompiler{compiler: *NewCompiler(config)}
}

type ExportOptions struct {
	IfNotExists               bool
	OnCluster                 string
	IncludeTemporary          bool
	AllowExternalDependencies bool
	Plain                     bool
}

type DropOptions struct {
	IfExists, Sync, Temporary bool
	OnCluster                 string
}

func (d DDLCompiler) renderer() *renderer {
	r := d.compiler.renderer()
	r.persisted, r.unqualified = true, true
	r.relations = make(map[TableRef]bool)
	return r
}

func (d DDLCompiler) CompileCreateTable(table TableDef, options ...ExportOptions) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, r.createTable(table, ddlOptions(options)), "")
}

func (d DDLCompiler) CompileCreateTemporaryTable(table TableDef, options ...ExportOptions) (CompiledQuery, error) {
	table.Temporary = true
	return d.CompileCreateTable(table, options...)
}

func (d DDLCompiler) CompileCreateMaterializedView(view MaterializedViewDef, options ...ExportOptions) (CompiledQuery, error) {
	r := d.renderer()
	return r.result(ModeCommand, r.createView(view, ddlOptions(options)), "")
}

func (d DDLCompiler) CompileDropTable(table TableRef, options ...DropOptions) (CompiledQuery, error) {
	var opts DropOptions
	if len(options) != 0 {
		opts = options[0]
	}
	r := d.renderer()
	w := borrowSQL()
	defer w.release()
	w.WriteString("DROP ")
	if opts.Temporary {
		w.WriteString("TEMPORARY ")
	}
	w.WriteString("TABLE ")
	if opts.IfExists {
		w.WriteString("IF EXISTS ")
	}
	w.write(r.relation(table), r.cluster(opts.OnCluster, opts.Temporary))
	if opts.Sync {
		w.WriteString(" SYNC")
	}
	return r.result(ModeCommand, w.String(), "")
}

func ddlOptions(options []ExportOptions) ExportOptions {
	if len(options) != 0 {
		return options[0]
	}
	return ExportOptions{}
}

func (r *renderer) cluster(name string, temporary bool) string {
	if name == "" {
		return ""
	}
	if temporary {
		return r.fail("temporary tables cannot use ON CLUSTER")
	}
	return " ON CLUSTER " + r.ident(name)
}

func (r *renderer) createTable(table TableDef, opts ExportOptions) string {
	ref := tableRef(&table)
	r.metadata.TableName = ref.Name
	sourceSpecs := 0
	for _, set := range []bool{table.CloneAs != nil, table.EmptyAs != nil, table.AsTable != nil, table.AsTableFunc != nil} {
		if set {
			sourceSpecs++
		}
	}
	hasSpecial := sourceSpecs > 0 || table.AsSelect != nil
	if sourceSpecs > 1 || (sourceSpecs > 0 && (table.AsSelect != nil || len(table.Columns) != 0)) {
		return r.fail("conflicting CREATE TABLE AS/CLONE/EMPTY specifications")
	}
	if table.Alias != "" || table.Temporary && table.Database != "" || (!hasSpecial && len(table.Columns) == 0) {
		return r.fail("invalid CREATE TABLE target or empty column list")
	}
	if table.OrReplace && table.Temporary {
		return r.fail("temporary tables cannot use OR REPLACE")
	}
	if table.OrReplace && opts.IfNotExists && !opts.Plain {
		return r.fail("CREATE OR REPLACE TABLE cannot combine with IF NOT EXISTS")
	}
	explicitOrCustomEngine := !table.Engine.IsZero()
	engine := tableEngine(table)
	if table.Temporary && !engine.AllowedInTemporary() {
		return r.fail("engine is not allowed for a temporary table")
	}
	if !engine.IsMergeTreeFamily() &&
		(table.HasOrderBy || len(table.OrderBy)+len(table.PartitionBy)+len(table.PrimaryKey)+len(table.TTL)+len(table.Indices)+len(table.Projections) != 0 || table.SampleBy != nil) {
		return r.fail("table clauses require a MergeTree engine")
	}

	w := borrowSQL()
	defer w.release()
	w.WriteString("CREATE ")
	if table.OrReplace {
		w.WriteString("OR REPLACE ")
	}
	if table.Temporary {
		w.WriteString("TEMPORARY ")
	}
	w.WriteString("TABLE ")
	if opts.IfNotExists && !opts.Plain {
		w.WriteString("IF NOT EXISTS ")
	}
	w.WriteString(r.relation(ref))
	if !opts.Plain {
		cluster := table.OnCluster
		if !table.Temporary {
			cluster = cmp.Or(cluster, opts.OnCluster)
		}
		w.WriteString(r.cluster(cluster, table.Temporary))
	}

	if table.CloneAs != nil {
		r.relations[*table.CloneAs] = true
		w.write(" CLONE AS ", r.relation(*table.CloneAs))
		return w.String()
	}

	if len(table.Columns) != 0 {
		w.WriteString(" (\n  ")
		seen := make(map[string]bool, len(table.Columns))
		for i, c := range table.Columns {
			if i != 0 {
				w.WriteString(",\n  ")
			}
			if seen[c.Name] {
				return r.fail("duplicate column %q", c.Name)
			}
			seen[c.Name] = true
			r.writeColumnDDL(w, c)
		}
		for _, c := range table.Columns {
			for _, f := range nestedFields(c) {
				name := c.Name + "." + f.Name
				if seen[name] {
					return r.fail("duplicate physical column %q", name)
				}
				seen[name] = true
			}
		}
		indices := slices.Clone(table.Indices)
		slices.SortFunc(indices, func(a, b IndexDef) int { return cmp.Compare(a.Name, b.Name) })
		for i, idx := range indices {
			if i > 0 && indices[i-1].Name == idx.Name || idx.Granularity == 0 {
				return r.fail("duplicate index or invalid granularity for %q", idx.Name)
			}
			r.check(sqllex.ValidateIdentifierRole(idx.Type, "index type"))
			w.write(",\n  INDEX ", r.ident(idx.Name), " ")
			r.writeRequired(w, idx.Expr)
			w.write(" TYPE ", idx.Type)
			r.writeArguments(w, idx.Args)
			w.write(" GRANULARITY ", strconv.FormatUint(idx.Granularity, 10))
		}
		projections := slices.Clone(table.Projections)
		slices.SortFunc(projections, func(a, b ProjectionDef) int { return cmp.Compare(a.Name, b.Name) })
		for i, p := range projections {
			if i > 0 && projections[i-1].Name == p.Name {
				return r.fail("duplicate table projection %q", p.Name)
			}
			w.write(",\n  PROJECTION ", r.ident(p.Name), " ")
			r.writeSubquery(w, p.Select)
		}
		constraints := slices.Clone(table.Constraints)
		slices.SortFunc(constraints, func(a, b ConstraintDef) int { return cmp.Compare(a.Name, b.Name) })
		for i, con := range constraints {
			if i > 0 && constraints[i-1].Name == con.Name {
				return r.fail("duplicate table constraint %q", con.Name)
			}
			var kind string
			switch con.Kind {
			case ConstraintCheck:
				kind = " CHECK "
			case ConstraintAssume:
				kind = " ASSUME "
			default:
				return r.fail("invalid constraint kind for %q", con.Name)
			}
			w.write(",\n  CONSTRAINT ", r.ident(con.Name), kind)
			r.writeRequired(w, con.Expr)
		}
		w.WriteString("\n)")
	}

	switch {
	case table.EmptyAs != nil:
		r.relations[*table.EmptyAs] = true
		w.write(" EMPTY AS ", r.relation(*table.EmptyAs))
	case table.AsTable != nil:
		r.relations[*table.AsTable] = true
		w.write(" AS ", r.relation(*table.AsTable))
	case table.AsTableFunc != nil:
		w.WriteString(" AS ")
		r.writeRequired(w, table.AsTableFunc)
	}

	if sourceSpecs == 0 || explicitOrCustomEngine {
		w.write("\nENGINE = ", r.engine(engine))
		for _, clause := range []struct {
			name  string
			exprs []ExprNode
		}{
			{"PARTITION BY", table.PartitionBy},
			{"PRIMARY KEY", table.PrimaryKey},
			{"ORDER BY", table.OrderBy},
		} {
			if len(clause.exprs) == 0 {
				if clause.name == "ORDER BY" && engine.IsMergeTreeFamily() && (table.HasOrderBy || len(table.PrimaryKey) == 0) {
					w.WriteString("\nORDER BY tuple()")
				}
				continue
			}
			w.write("\n", clause.name, " ")
			if len(clause.exprs) > 1 {
				w.WriteByte('(')
			}
			r.writeList(w, clause.exprs)
			if len(clause.exprs) > 1 {
				w.WriteByte(')')
			}
		}
	}
	if table.SampleBy != nil {
		w.WriteString("\nSAMPLE BY ")
		r.writeRequired(w, table.SampleBy)
	}
	if len(table.TTL) != 0 {
		w.WriteString("\nTTL ")
		r.writeList(w, table.TTL)
	}
	if len(table.Settings) != 0 {
		r.writeSettings(w, "\nSETTINGS ", table.Settings)
	}
	if table.AsSelect != nil {
		w.write("\nAS ", r.selectSQL(table.AsSelect, false))
	}
	if table.Comment != "" {
		w.write("\nCOMMENT ", sqllex.QuoteSQLString(table.Comment))
	}
	return w.String()
}

func (r *renderer) writeColumnDDL(w sqlWriter, c ColumnDef) {
	typ := c.Type
	if len(c.Nested) != 0 {
		if typ.Kind() != chtype.Invalid && typ.Kind() != chtype.Nested {
			r.fail("column %q has inconsistent Nested metadata", c.Name)
			return
		}
		fields := make([]string, 0, len(c.Nested))
		for _, f := range c.Nested {
			r.check(sqllex.ValidateIdentifier(f.Name))
			fields = append(fields, f.Name+" "+r.typ(f.Type))
		}
		var err error
		nested, err := chtype.Parse("Nested(" + joinComma(fields) + ")")
		r.check(err)
		if typ.Kind() != chtype.Invalid && !typ.Equal(nested) {
			r.fail("column %q has inconsistent Nested types", c.Name)
			return
		}
		typ = nested
	}
	w.write(r.physical(c.Name), " ", r.typ(typ))
	mode := c.DefaultMode
	if c.Role > ColumnEphemeral || mode > DefaultEphemeral {
		r.fail("invalid role or default mode for column %q", c.Name)
		return
	}
	roleMode := [...]DefaultMode{DefaultNone, DefaultMaterialized, DefaultAlias, DefaultEphemeral}[c.Role]
	if roleMode != DefaultNone {
		if mode != DefaultNone && mode != roleMode {
			r.fail("role conflicts with default mode for column %q", c.Name)
			return
		}
		mode = roleMode
	}
	switch mode {
	case DefaultNone:
		if c.DefaultExpr != nil || c.DefaultValue != nil {
			r.fail("column %q has a default without a mode", c.Name)
			return
		}
	case DefaultValue:
		if c.DefaultExpr != nil {
			r.fail("column %q has both default value and expression", c.Name)
			return
		}
		w.write(" DEFAULT ", r.literal(typ, c.DefaultValue))
	default:
		if c.DefaultValue != nil {
			r.fail("column %q has both default value and expression", c.Name)
			return
		}
		w.WriteString([...]string{DefaultExpr: " DEFAULT", DefaultMaterialized: " MATERIALIZED", DefaultAlias: " ALIAS", DefaultEphemeral: " EPHEMERAL"}[mode])
		if c.DefaultExpr != nil || mode != DefaultEphemeral {
			w.WriteByte(' ')
			r.writeRequired(w, c.DefaultExpr)
		}
	}
	if c.HasComment || c.Comment != "" {
		w.write(" COMMENT ", sqllex.QuoteSQLString(c.Comment))
	}
	if len(c.Codecs) != 0 {
		w.WriteString(" CODEC(")
		for i, codec := range c.Codecs {
			r.check(sqllex.ValidateIdentifierRole(codec.Name, "codec"))
			w.separator(i)
			w.WriteString(codec.Name)
			r.writeArguments(w, codec.Args)
		}
		w.WriteByte(')')
	}
	if c.TTL != nil {
		w.WriteString(" TTL ")
		r.writeRequired(w, c.TTL)
	}
}

func (r *renderer) engine(e EngineDef) string {
	if e.Kind == EngineCustom {
		if e.Replicated || e.ZooKeeperPath != "" || e.ReplicaName != "" {
			return r.fail("custom engine does not support replica options")
		}
		r.check(sqllex.ValidateIdentifierRole(e.CustomName, "engine"))
		if len(e.CustomArgs) == 0 {
			return e.CustomName
		}
		w := borrowSQL()
		defer w.release()
		w.write(e.CustomName, "(")
		r.writeList(w, e.CustomArgs)
		w.WriteByte(')')
		return w.String()
	}
	names := [...]string{
		EngineMergeTree: "MergeTree", EngineReplacingMergeTree: "ReplacingMergeTree",
		EngineAggregatingMergeTree: "AggregatingMergeTree", EngineSummingMergeTree: "SummingMergeTree",
		EngineCollapsingMergeTree: "CollapsingMergeTree", EngineVersionedCollapsingMergeTree: "VersionedCollapsingMergeTree",
		EngineGraphiteMergeTree: "GraphiteMergeTree", EngineCoalescingMergeTree: "CoalescingMergeTree",
		EngineMemory: "Memory", EngineLog: "Log", EngineTinyLog: "TinyLog", EngineStripeLog: "StripeLog",
		EngineDistributed: "Distributed", EngineBuffer: "Buffer", EngineNull: "Null",
	}
	if e.Kind < EngineMergeTree || e.Kind > EngineNull {
		return r.fail("invalid engine kind")
	}
	sql := names[e.Kind]
	var args []string
	if e.Replicated {
		if !e.IsMergeTreeFamily() || e.ZooKeeperPath == "" || e.ReplicaName == "" {
			return r.fail("replicated engine requires a MergeTree engine, ZooKeeper path, and replica name")
		}
		sql = "Replicated" + sql
		args = append(args, sqllex.QuoteSQLString(e.ZooKeeperPath), sqllex.QuoteSQLString(e.ReplicaName))
	} else if e.ZooKeeperPath != "" || e.ReplicaName != "" {
		return r.fail("replica arguments require a replicated engine")
	}
	switch e.Kind {
	case EngineReplacingMergeTree:
		if e.VersionColumn != "" {
			args = append(args, r.physical(e.VersionColumn))
		}
		if e.IsDeletedColumn != "" {
			if e.VersionColumn == "" {
				return r.fail("ReplacingMergeTree deletion column requires a version column")
			}
			args = append(args, r.physical(e.IsDeletedColumn))
		}
	case EngineSummingMergeTree, EngineCoalescingMergeTree:
		if len(e.SummingColumns) != 0 {
			names := make([]string, 0, len(e.SummingColumns))
			for _, name := range e.SummingColumns {
				names = append(names, r.physical(name))
			}
			args = append(args, "("+joinComma(names)+")")
		}
	case EngineCollapsingMergeTree, EngineVersionedCollapsingMergeTree:
		args = append(args, r.physical(e.SignColumn))
		if e.Kind == EngineVersionedCollapsingMergeTree {
			args = append(args, r.physical(e.VersionColumn))
		}
	case EngineGraphiteMergeTree:
		if e.GraphiteConfig == "" {
			return r.fail("GraphiteMergeTree requires a configuration name")
		}
		args = append(args, sqllex.QuoteSQLString(e.GraphiteConfig))
	case EngineDistributed:
		if e.DistributedCluster == "" || e.DistributedDatabase == "" || e.DistributedTable == "" {
			return r.fail("Distributed requires cluster, database, and table")
		}
		args = append(args, sqllex.QuoteSQLString(e.DistributedCluster), sqllex.QuoteSQLString(e.DistributedDatabase), sqllex.QuoteSQLString(e.DistributedTable))
		if e.DistributedShardingKey != nil {
			args = append(args, r.required(e.DistributedShardingKey))
		}
		if e.DistributedPolicy != "" {
			if e.DistributedShardingKey == nil {
				return r.fail("Distributed policy requires a sharding key")
			}
			args = append(args, sqllex.QuoteSQLString(e.DistributedPolicy))
		}
	case EngineBuffer:
		args = append(args, r.ident(e.BufferDatabase), r.ident(e.BufferTable))
		if e.BufferNumLayers == 0 || e.BufferMinTime > e.BufferMaxTime || e.BufferMinRows > e.BufferMaxRows || e.BufferMinBytes > e.BufferMaxBytes {
			return r.fail("invalid Buffer engine thresholds")
		}
		for _, n := range []uint64{e.BufferNumLayers, e.BufferMinTime, e.BufferMaxTime, e.BufferMinRows, e.BufferMaxRows, e.BufferMinBytes, e.BufferMaxBytes} {
			args = append(args, strconv.FormatUint(n, 10))
		}
	}
	if len(args) != 0 {
		sql += "(" + joinComma(args) + ")"
	}
	return sql
}

func (r *renderer) createView(view MaterializedViewDef, opts ExportOptions) string {
	ref := TableRef{Database: view.Database, Name: view.Name}
	r.metadata.TableName = view.Name
	if view.OrReplace && (view.IfNotExists || opts.IfNotExists) && !opts.Plain {
		return r.fail("CREATE OR REPLACE MATERIALIZED VIEW cannot combine with IF NOT EXISTS")
	}
	w := borrowSQL()
	defer w.release()
	if view.OrReplace {
		w.WriteString("CREATE OR REPLACE MATERIALIZED VIEW ")
	} else {
		w.WriteString("CREATE MATERIALIZED VIEW ")
	}
	if (view.IfNotExists || opts.IfNotExists) && !opts.Plain {
		w.WriteString("IF NOT EXISTS ")
	}
	w.WriteString(r.relation(ref))
	if !opts.Plain {
		w.WriteString(r.cluster(cmp.Or(view.OnCluster, opts.OnCluster), false))
	}
	if view.Refresh != nil {
		r.writeRefreshClause(w, view.Refresh)
	}
	if view.ToTable != "" {
		if !view.Engine.IsZero() || view.Populate {
			return r.fail("materialized view TO cannot specify ENGINE or POPULATE")
		}
		target := TableRef{Database: view.ToDatabase, Name: view.ToTable}
		r.relations[target] = true
		w.write(" TO ", r.relation(target))
	} else if view.ToDatabase != "" || view.Engine.IsZero() {
		return r.fail("materialized view requires a TO target or engine")
	} else {
		w.write("\nENGINE = ", r.engine(view.Engine))
		if view.Engine.IsMergeTreeFamily() {
			w.WriteString("\nORDER BY tuple()")
		}
	}
	if view.Populate {
		w.WriteString("\nPOPULATE")
	}
	if view.ToTable != "" {
		view.Select = aliasJoinedColumns(view.Select)
	}
	selectSQL := r.selectSQL(view.Select, false)
	settings := slices.Clone(view.Settings)
	r.settings = append(r.settings, view.Settings...)
	if len(r.forced) != 0 {
		for key, value := range r.forced {
			if !slices.ContainsFunc(settings, func(s Setting) bool { return s.Key == key }) {
				settings = append(settings, Setting{Key: key, Value: value})
			}
		}
	}
	renamed := r.viewColumns(view)
	if len(settings)+len(renamed) != 0 {
		// An outer SELECT gives view-level settings their own scope.
		w.write("\nAS SELECT ")
		if len(renamed) == 0 {
			w.WriteByte('*')
		}
		for i, col := range renamed {
			w.separator(i)
			r.writeInnerColumn(w, col)
			w.write(" AS ", r.physical(col.target))
		}
		w.write(" FROM (", selectSQL, ") AS ", innerSelect)
		if len(settings) != 0 {
			r.writeSettings(w, " SETTINGS ", settings)
		}
	} else {
		w.write("\nAS ", selectSQL)
	}
	if view.Comment != "" {
		w.write("\nCOMMENT ", sqllex.QuoteSQLString(view.Comment))
	}
	return w.String()
}

// viewColumns checks the view's output against a known TO table, which
// ClickHouse fills by column name. It returns a mapping only when an output name
// differs from its physical target, so matching views keep their DDL.
func (r *renderer) viewColumns(view MaterializedViewDef) []mappedColumn {
	if view.To == nil || view.Select == nil || !resolvableProjections(view.Select) {
		return nil
	}
	target := r.insertTarget(view.To, "", "")
	r.metadata.TableName = view.Name
	mapped := r.mapProjections("materialized view", target, &InsertFromSelectPlan{Select: view.Select})
	if slices.ContainsFunc(mapped, func(c mappedColumn) bool { return c.field != "" || c.source != c.target }) {
		return mapped
	}
	return nil
}

// aliasJoinedColumns names the columns ClickHouse would otherwise return as
// `source.column` because another source has the same name. With a single join,
// the root table keeps its short names. An explicit alias equal to the column
// name is normally not rendered, so it is kept when a source has unknown columns.
func aliasJoinedColumns(q *SelectPlan) *SelectPlan {
	if q == nil || q.From == nil || len(q.Joins) == 0 {
		return q
	}
	sources, opaque := make(map[string]int), false
	for _, src := range q.sources() {
		names := sourceColumns(src)
		opaque = opaque || len(names) == 0
		for _, name := range names {
			sources[name]++
		}
	}
	root := q.From.SourceID
	if root == 0 && q.From.Table != nil {
		root = q.From.Table.SourceID
	}
	named := *q
	named.Projections = slices.Clone(effectiveProjections(q))
	for i, p := range named.Projections {
		c, ok := directColumn(p.Expr)
		_, alias := projectionName(p)
		if !ok || alias != c.Name || c.SourceID == root && len(q.Joins) == 1 {
			continue
		}
		_, bare := nodeValue(p.Expr).(ColumnRef)
		if sources[c.Name] > 1 || opaque && !bare {
			named.Projections[i].Alias = alias
		}
	}
	return &named
}

func sourceColumns(src *TableSource) []string {
	query := src.Subquery
	if src.CTE != nil {
		query = src.CTE.Query
	}
	var names []string
	if src.Table != nil {
		for _, c := range src.Table.Columns {
			names = append(names, c.Name)
		}
	} else if query != nil {
		for _, p := range effectiveProjections(query) {
			_, alias := projectionName(p)
			names = append(names, alias)
		}
	}
	return names
}

// resolvableProjections reports whether every output name is known without a
// server. A star, a COLUMNS matcher, or unnamed raw SQL can produce any name.
func resolvableProjections(q *SelectPlan) bool {
	projections := effectiveProjections(q)
	return len(projections) != 0 && !slices.ContainsFunc(projections, func(p Projection) bool {
		switch nodeValue(p.Expr).(type) {
		case StarExpr, ColumnsExpr:
			return true
		case RawFragment:
			_, alias := projectionName(p)
			return alias == ""
		}
		return false
	})
}

func (r *renderer) writeRefreshInterval(w sqlWriter, prefix string, iv cktype.Interval) {
	if err := iv.Validate(); err != nil {
		r.check(err)
		return
	}
	w.write(prefix, strconv.FormatInt(iv.Int64(), 10), " ", iv.Unit().SQLUnit())
}

func (r *renderer) writeRefreshClause(w sqlWriter, ref *RefreshClause) {
	switch ref.Mode {
	case RefreshEvery:
		r.writeRefreshInterval(w, "\nREFRESH EVERY ", ref.Interval)
	case RefreshAfter:
		r.writeRefreshInterval(w, "\nREFRESH AFTER ", ref.Interval)
	default:
		r.fail("invalid materialized view refresh mode")
		return
	}
	if ref.Offset != nil {
		if ref.Mode != RefreshEvery {
			r.fail("REFRESH OFFSET requires REFRESH EVERY")
			return
		}
		r.writeRefreshInterval(w, " OFFSET ", *ref.Offset)
	}
	if ref.Randomize != nil {
		r.writeRefreshInterval(w, " RANDOMIZE FOR ", *ref.Randomize)
	}
	if len(ref.DependsOn) != 0 {
		w.WriteString(" DEPENDS ON ")
		for i, dep := range ref.DependsOn {
			w.separator(i)
			r.relations[dep] = true
			w.WriteString(r.relation(dep))
		}
	}
	if len(ref.Settings) != 0 {
		r.writeSettings(w, " SETTINGS ", ref.Settings)
	}
	if ref.Append {
		w.WriteString(" APPEND")
	}
}

type schemaObject struct {
	statement string
	deps      []TableRef
	temporary bool
}

func ExportDDL(schema SchemaDef, opts ExportOptions) ([]byte, error) {
	var compiler DDLCompiler
	objects := make(map[TableRef]schemaObject)
	add := func(ref TableRef, r *renderer, stmt string, temporary bool) error {
		q, err := r.result(ModeCommand, stmt, "")
		if err != nil {
			return fmt.Errorf("ir: %s: %w", qualified(ref), err)
		}
		if _, ok := objects[ref]; ok {
			return fmt.Errorf("ir: duplicate schema object %s", qualified(ref))
		}
		objects[ref] = schemaObject{statement: q.Statement, deps: slices.SortedFunc(maps.Keys(r.relations), compareRefs), temporary: temporary}
		return nil
	}

	for _, table := range schema.Tables {
		r := compiler.renderer()
		for _, ref := range table.DependsOn {
			r.relation(ref)
			r.relations[ref] = true
		}
		switch table.Engine.Kind {
		case EngineBuffer:
			r.relations[TableRef{Database: table.Engine.BufferDatabase, Name: table.Engine.BufferTable}] = true
		case EngineDistributed:
			r.relations[TableRef{Database: table.Engine.DistributedDatabase, Name: table.Engine.DistributedTable}] = true
		}
		if err := add(tableRef(&table), r, r.createTable(table, opts), table.Temporary); err != nil {
			return nil, err
		}
	}
	for _, view := range schema.MaterializedViews {
		r := compiler.renderer()
		ref := TableRef{Database: view.Database, Name: view.Name}
		if err := add(ref, r, r.createView(view, opts), false); err != nil {
			return nil, err
		}
	}
	return orderSchema(objects, opts)
}

func qualified(ref TableRef) string {
	if ref.Database == "" {
		return ref.Name
	}
	return ref.Database + "." + ref.Name
}

func compareRefs(a, b TableRef) int { return cmp.Compare(qualified(a), qualified(b)) }

func orderSchema(objects map[TableRef]schemaObject, opts ExportOptions) ([]byte, error) {
	degree := make(map[TableRef]int)
	dependents := make(map[TableRef][]TableRef)
	var ready []TableRef
	keys := slices.SortedFunc(maps.Keys(objects), compareRefs)
	for _, ref := range keys {
		obj := objects[ref]
		seen := make(map[TableRef]bool)
		for _, dep := range obj.deps {
			if dep.Database == "" && ref.Database != "" {
				if _, ok := objects[TableRef{Database: ref.Database, Name: dep.Name}]; ok {
					dep.Database = ref.Database
				}
			}
			if seen[dep] {
				continue
			}
			seen[dep] = true
			parent, ok := objects[dep]
			if !ok {
				if opts.AllowExternalDependencies {
					continue
				}
				return nil, fmt.Errorf("ir: %s has unresolved dependency %s", qualified(ref), qualified(dep))
			}
			if parent.temporary && !obj.temporary {
				return nil, fmt.Errorf("ir: %s depends on temporary object %s", qualified(ref), qualified(dep))
			}
			degree[ref]++
			dependents[dep] = append(dependents[dep], ref)
		}
		if degree[ref] == 0 {
			ready = append(ready, ref)
		}
	}
	var out strings.Builder
	emitted := 0
	for len(ready) != 0 {
		ref := ready[0]
		ready = ready[1:]
		obj := objects[ref]
		if !obj.temporary || opts.IncludeTemporary {
			out.WriteString(obj.statement)
			const marker = "__ir_statement_end"
			if !strings.HasSuffix(sqllex.RedactSQL(obj.statement+" "+marker, 0), " "+marker) {
				out.WriteByte('\n')
			}
			out.WriteString(";\n")
		}
		emitted++
		for _, child := range dependents[ref] {
			degree[child]--
			if degree[child] == 0 {
				i, _ := slices.BinarySearchFunc(ready, child, compareRefs)
				ready = slices.Insert(ready, i, child)
			}
		}
	}
	if emitted != len(objects) {
		var names []string
		for _, ref := range keys {
			if degree[ref] > 0 {
				names = append(names, qualified(ref))
			}
		}
		return nil, fmt.Errorf("ir: schema dependency cycle involving %s", joinComma(names))
	}
	return []byte(out.String()), nil
}

func ExportSchemaSQL(w io.Writer, schema SchemaDef, opts ExportOptions) error {
	data, err := ExportDDL(schema, opts)
	if err != nil {
		return err
	}
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}
