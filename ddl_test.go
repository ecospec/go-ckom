package ckom

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestExportSchemaSQLRejectsNilWriter(t *testing.T) {
	var buf *bytes.Buffer
	for _, w := range []io.Writer{nil, buf} {
		requireKind(t, ExportSchemaSQL(w, NewSchema(), ExportOptions{}), ErrorKindClientValidation)
	}
}

func TestDDLExportAndViews(t *testing.T) {
	options := TableOptions{Columns: []AnyColumn{Column("data", UInt64())}}
	source := NewTableIn("prod", "source", Memory{}, options)
	dest := NewTableIn("prod", "dest", Memory{}, options)
	temp := NewTable("temp", Memory{}, TableOptions{Temporary: true, Columns: options.Columns})
	bridge := NewTableIn("prod", "bridge", Memory{}, TableOptions{Columns: options.Columns, DependsOn: []TableRef{source.Ref()}})
	view := NewMaterializedViewIn("prod", "visible", MaterializedViewOptions{
		To: dest.Ref(), Select: From(source), IfNotExists: true, OnCluster: "named",
		Settings: []Setting{SettingKV("max_threads", 2)}, Comment: "owner's view",
	})
	inline := NewMaterializedView("inline", MaterializedViewOptions{Engine: SummingMergeTree{}, Select: From(dest), Populate: true})
	s1, s2 := NewSchema(), NewSchema()
	for _, table := range []AnyTable{bridge, temp, source, dest} {
		s1.MustRegisterTable(table)
	}
	for _, table := range []AnyTable{dest, source, temp, bridge} {
		s2.MustRegisterTable(table)
	}
	s1.MustRegisterMaterializedView(view)
	s1.MustRegisterMaterializedView(inline)
	s2.MustRegisterMaterializedView(inline)
	s2.MustRegisterMaterializedView(view)

	opts := ExportOptions{IfNotExists: true, OnCluster: "def_cluster"}
	p1, err := ExportDDL(s1, opts)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := ExportDDL(s2, opts)
	if err != nil || !bytes.Equal(p1, p2) {
		t.Fatalf("order is not deterministic: %v\n%s\n%s", err, p1, p2)
	}
	var buf bytes.Buffer
	if err := ExportSchemaSQL(&buf, s1, opts); err != nil || !bytes.Equal(buf.Bytes(), p1) {
		t.Fatal(err, buf.String())
	}
	for _, needle := range []string{
		"CREATE TABLE IF NOT EXISTS `prod`.`source` ON CLUSTER `def_cluster`",
		"CREATE MATERIALIZED VIEW IF NOT EXISTS `prod`.`visible` ON CLUSTER `named` TO `prod`.`dest`",
		"SETTINGS max_threads = 2", "COMMENT 'owner\\'s view'", "ENGINE = SummingMergeTree", "POPULATE",
	} {
		if !strings.Contains(string(p1), needle) {
			t.Errorf("missing %q in %s", needle, p1)
		}
	}
	if bytes.Contains(p1, []byte("TEMPORARY")) || bytes.Index(p1, []byte("`source`")) > bytes.Index(p1, []byte("`bridge`")) {
		t.Fatalf("unexpected temporary or dependency order: %s", p1)
	}
	plain, err := ExportDDL(s1, ExportOptions{IfNotExists: true, OnCluster: "custom", Plain: true, IncludeTemporary: true})
	if err != nil || !bytes.Contains(plain, []byte("CREATE TEMPORARY TABLE")) || bytes.Contains(plain, []byte("ON CLUSTER")) ||
		bytes.Contains(plain, []byte("IF NOT EXISTS")) {
		t.Fatalf("unexpected plain export: %v\n%s", err, plain)
	}
	compiled, err := CompileCreateMaterializedView(view, ExportOptions{Plain: true})
	if err != nil || compiled.TableName != "visible" || !strings.Contains(compiled.Statement, "TO `prod`.`dest`") {
		t.Fatal(compiled, err)
	}
	if q, err := CompileCreateTemporaryTable(temp); err != nil || q.TableName != "temp" || !strings.Contains(q.Statement, "CREATE TEMPORARY TABLE") {
		t.Fatal(q, err)
	}
	if q, err := CompileDropTable(temp); err != nil || q.Statement != "DROP TEMPORARY TABLE `temp`" {
		t.Fatal(q, err)
	}
	if q, err := CompileDropTableName("prod", "dest", DropOptions{IfExists: true, Sync: true, OnCluster: "primary"}); err != nil || q.Statement != "DROP TABLE IF EXISTS `prod`.`dest` ON CLUSTER `primary` SYNC" || q.TableName != "dest" {
		t.Fatal(q, err)
	}
	_, err = CompileDropTableName("", "bad-name")
	requireValidation(t, err, "identifier")
}

type ddlWriter struct {
	calls int
	err   error
}

func (w *ddlWriter) Write(b []byte) (int, error) { w.calls++; return len(b) / 2, w.err }

func TestDDLValidationAndWriterErrors(t *testing.T) {
	cols := []AnyColumn{Column("v", UInt64())}
	a := NewTable("a", Memory{}, TableOptions{Columns: cols, DependsOn: []TableRef{{Name: "b"}}})
	b := NewTable("b", Memory{}, TableOptions{Columns: cols, DependsOn: []TableRef{{Name: "a"}}})
	s := NewSchema()
	s.MustRegisterTable(a)
	w := new(ddlWriter)
	requireValidation(t, ExportSchemaSQL(w, s, ExportOptions{}), "b")
	if w.calls != 0 {
		t.Fatal("wrote before validation")
	}
	if _, err := ExportDDL(s, ExportOptions{AllowExternalDependencies: true}); err != nil {
		t.Fatal(err)
	}
	if err := ExportSchemaSQL(w, s, ExportOptions{AllowExternalDependencies: true}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	w.err = errors.New("disk failed")
	if err := ExportSchemaSQL(w, s, ExportOptions{AllowExternalDependencies: true}); !errors.Is(err, w.err) {
		t.Fatal(err)
	}
	s.MustRegisterTable(b)
	_, err := ExportDDL(s, ExportOptions{})
	requireValidation(t, err, "cycle")
	_, err = CompileCreateTemporaryTable(NewTable("bad-table", Memory{}))
	requireValidation(t, err, "identifier")
	_, err = CompileCreateTemporaryTable(NewTable("bad", ReplicatedMergeTree{ZooKeeperPath: "/a", ReplicaName: "r"}, TableOptions{Columns: cols}))
	requireValidation(t, err, "temporary")
	_, err = CompileCreateTable(NewTable("t", MergeTree{}, TableOptions{Columns: []AnyColumn{Column("x", UInt64()).DefaultExpr(Param(UInt64(), 1))}}))
	requireValidation(t, err, "persisted DDL")
	_, err = CompileCreateMaterializedView(NewMaterializedView("bad", MaterializedViewOptions{To: a, Engine: Memory{}, Select: From(a)}))
	requireValidation(t, err, "cannot specify")
	_, err = CompileCreateMaterializedView(NewMaterializedView("bad", MaterializedViewOptions{Engine: Distributed{ShardingKey: RawExpr[int](Fragment{})}, Select: From(a)}))
	requireValidation(t, err, "missing expression")
}
