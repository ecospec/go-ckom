package ckom

import (
	"io"

	"github.com/MunMunMiao/go-ckom/internal/ir"
)

// ExportOptions controls schema export and CREATE rendering.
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

type CompiledDDL struct {
	Statement string
	TableName string
}

func ExportDDL(schema Schema, opts ExportOptions) ([]byte, error) {
	data, err := ir.ExportDDL(schema.irSchema(), ir.ExportOptions(opts))
	if err != nil {
		return nil, validationError("export DDL", err)
	}
	return data, nil
}

func ExportSchemaSQL(w io.Writer, schema Schema, opts ExportOptions) error {
	if isNil(w) {
		return invalidConfig("missing schema writer")
	}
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

var ddlCompiler = ir.NewDDLCompiler(ir.CompilerConfig{})

func exportOptions(opts []ExportOptions) []ir.ExportOptions {
	out := make([]ir.ExportOptions, len(opts))
	for i, o := range opts {
		out[i] = ir.ExportOptions(o)
	}
	return out
}

func createDDL(q ir.CompiledQuery, err error, operation string) (CompiledDDL, error) {
	if err != nil {
		return CompiledDDL{}, validationError(operation, err)
	}
	return CompiledDDL{Statement: q.Statement, TableName: q.Metadata.TableName}, nil
}

func CompileCreateTable[E Engine](table Table[E], opts ...ExportOptions) (CompiledDDL, error) {
	d, err := table.irTable()
	if err != nil {
		return CompiledDDL{}, validationError("create table", err)
	}
	q, err := ddlCompiler.CompileCreateTable(d, exportOptions(opts)...)
	return createDDL(q, err, "create table")
}

func CompileCreateTemporaryTable[E Engine](table Table[E], opts ...ExportOptions) (CompiledDDL, error) {
	d, err := table.irTable()
	if err != nil {
		return CompiledDDL{}, validationError("create temporary table", err)
	}
	q, err := ddlCompiler.CompileCreateTemporaryTable(d, exportOptions(opts)...)
	return createDDL(q, err, "create temporary table")
}

func CompileCreateMaterializedView(mv MaterializedView, opts ...ExportOptions) (CompiledDDL, error) {
	d, err := mv.irView()
	if err != nil {
		return CompiledDDL{}, validationError("create materialized view", err)
	}
	q, err := ddlCompiler.CompileCreateMaterializedView(d, exportOptions(opts)...)
	return createDDL(q, err, "create materialized view")
}

func CompileDropTable[E Engine](table Table[E], opts ...DropOptions) (CompiledDDL, error) {
	if len(opts) == 0 && table.def.Temporary {
		opts = []DropOptions{{Temporary: true}}
	}
	return CompileDropTableName(table.Database(), table.Name(), opts...)
}

func CompileDropTableName(database, name string, opts ...DropOptions) (CompiledDDL, error) {
	var options ir.DropOptions
	if len(opts) != 0 {
		options = ir.DropOptions(opts[0])
	}
	q, err := ddlCompiler.CompileDropTable(TableRef{Database: database, Name: name}.irRef(), options)
	q.Metadata.TableName = name
	return createDDL(q, err, "drop table")
}
