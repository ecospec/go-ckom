package ckom

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCompileTimeGuards(t *testing.T) {
	t.Parallel()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	module := "module guardtest\n\ngo 1.27\n\nrequire github.com/MunMunMiao/go-ckom v0.0.0\nreplace github.com/MunMunMiao/go-ckom => " + strconv.Quote(root) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(module), 0o600); err != nil {
		t.Fatal(err)
	}
	source := `package main
import c "github.com/MunMunMiao/go-ckom"
import "github.com/MunMunMiao/go-ckom/cksql"
var mt = c.NewTable("mt", c.MergeTree{})
var replacing = c.NewTable("replacing", c.ReplacingMergeTree{})
var memory = c.NewTable("memory", c.Memory{})
var col = c.Column("n", c.Int32())
var computed = col.Alias(c.Literal(c.Int32(), int32(1)))
var ephemeral = col.Ephemeral()
func write(c.WriteColumn) {}
func read(c.Expr[int32]) {}
func sql(c.Fragment) {}
var text = "SELECT 1"
const constant = "SELECT ?"
func main() {
BODY
}
`
	build := func(t *testing.T, name, body string) (string, error) {
		t.Helper()
		filename := name + ".go"
		if err := os.WriteFile(filepath.Join(dir, filename), []byte(strings.Replace(source, "BODY", body, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "go", "build", "-o", filepath.Join(dir, name), filename)
		cmd.Dir = dir
		cmd.Env = append(cmd.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	baseline := `
		_ = c.Final(c.From(replacing))
		_ = c.Prewhere(c.From(mt), c.Eq(col, 1))
		_ = c.Sample(c.From(mt), 0.1)
		_ = c.From(memory)
		write(col)
		write(ephemeral)
		read(computed)
		read(ephemeral.Ref())
		sql(cksql.SQL("SELECT 1"))
		sql(cksql.SQL(constant + " + 1", text))
	`
	if out, err := build(t, "baseline", baseline); err != nil {
		t.Fatalf("baseline failed to compile: %v\n%s", err, out)
	}
	for _, tc := range []struct{ name, body, diagnostic string }{
		{"final_merge_tree", "_ = c.Final(c.From(mt))", "FinalizableEngine"},
		{"final_memory", "_ = c.Final(c.From(memory))", "FinalizableEngine"},
		{"prewhere_memory", "_ = c.Prewhere(c.From(memory), c.Eq(col, 1))", "MergeTreeFamily"},
		{"sample_memory", "_ = c.Sample(c.From(memory), 0.2)", "MergeTreeFamily"},
		{"computed_write", "write(computed)", "irWriteColumn"},
		{"ephemeral_read", "read(ephemeral)", "Expr[int32]"},
		{"comparison_type", `_ = c.Eq(col, "wrong")`, "int32"},
		{"row_binder_type", `_ = c.From(mt).SelectRow(func(b *c.RowBinder, row *struct{ Field string }) { b.Bind(col, &row.Field) })`, "int32"},
		{"append_computed_column", `var b *c.BatchWriter; _ = c.AppendColumn(b, computed, []int32{1})`, "WritableCol"},
		{"sql_variable", `sql(cksql.SQL(text))`, "text"},
		{"sql_concatenation", `sql(cksql.SQL("SELECT " + text))`, "constant"},
		{"sql_conversion", `sql(cksql.SQL(string([]byte{49})))`, "constant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := build(t, tc.name, tc.body)
			if err == nil || !strings.Contains(out, tc.diagnostic) || !strings.Contains(out, tc.name+".go:") {
				t.Fatalf("expected compilation failure containing %q, got %v\n%s", tc.diagnostic, err, out)
			}
		})
	}
}
