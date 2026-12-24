// Package schema provides declarative ClickHouse table definitions, type descriptors,
// open capability-tagged engines, column write/read roles, and deterministic DDL generation.
package schema

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

type Cap interface{ capMarker() }
type CapPlain struct{}
type CapMergeTree struct{}
type CapFinalizable struct{}

func (CapPlain) capMarker()       {}
func (CapMergeTree) capMarker()   {}
func (CapFinalizable) capMarker() {}

type MergeTreeCap interface {
	Cap
	CapMergeTree | CapFinalizable
}
type FinalizableCap interface {
	Cap
	CapFinalizable
}
type EngineColRef interface {
	ColumnName() string
	TypeDesc() chtype.TypeDesc
	columnSourceID() uint64
}
type Engine[C Cap] struct {
	sql     string
	colRefs []EngineColRef
	err     error
}

func (e Engine[C]) EngineSQL() string { return e.sql }
func CustomEngine[C Cap](engineSQL string, colRefs ...EngineColRef) Engine[C] {
	if strings.TrimSpace(engineSQL) == "" {
		return Engine[C]{err: fmt.Errorf("schema.CustomEngine: engine SQL must not be empty")}
	}
	return Engine[C]{sql: engineSQL, colRefs: slices.Clone(colRefs)}
}

type DistConfig struct {
	Cluster, Database, Table, PolicyName string
	ShardingKey                          expr.AnyExpr
}

func Distributed[C Cap](local Engine[C], cfg DistConfig) Engine[C] {
	if cfg.Cluster == "" || cfg.Table == "" {
		return Engine[C]{err: fmt.Errorf("schema.Distributed: cluster and table are required")}
	}
	var b strings.Builder
	err := local.err
	b.WriteString("Distributed(" + sqllex.QuoteSQLString(cfg.Cluster) + ", " + sqllex.QuoteSQLString(cfg.Database) + ", " + sqllex.QuoteSQLString(cfg.Table))
	if cfg.ShardingKey != nil {
		s, rerr := renderInlineUnqualified(cfg.ShardingKey.ExprAST())
		err = cmp.Or(err, rerr)
		b.WriteString(", " + s)
	}
	if cfg.PolicyName != "" {
		b.WriteString(", " + sqllex.QuoteSQLString(cfg.PolicyName))
	}
	b.WriteByte(')')
	return Engine[C]{sql: b.String(), colRefs: slices.Clone(local.colRefs), err: err}
}

func validateCol(engineName, role string, want chtype.Kind, c EngineColRef) error {
	if c == nil {
		return fmt.Errorf("schema.%s: %s column is nil", engineName, role)
	}
	k := chtype.UnwrapValueType(c.TypeDesc()).Kind()
	if want != chtype.Invalid {
		if k != want {
			return fmt.Errorf("schema.%s: %s column %q has type %s, expected %s", engineName, role, c.ColumnName(), c.TypeDesc().Format(), want)
		}
		return nil
	}
	switch k {
	case chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64, chtype.Int128, chtype.Int256, chtype.UInt8, chtype.UInt16, chtype.UInt32, chtype.UInt64, chtype.UInt128, chtype.UInt256, chtype.Date, chtype.Date32, chtype.DateTime, chtype.DateTime64:
		return nil
	}
	return fmt.Errorf("schema.%s: version column %q has unsupported type %s", engineName, c.ColumnName(), c.TypeDesc().Format())
}
func buildEngine[C Cap](name string, repl bool, zk, rep string, tupleCols bool, cols []EngineColRef, err error) Engine[C] {
	if err != nil {
		return Engine[C]{err: err}
	}
	var b strings.Builder
	b.WriteString(name + "(")
	if repl {
		b.WriteString(sqllex.QuoteSQLString(zk) + ", " + sqllex.QuoteSQLString(rep))
		if len(cols) > 0 {
			b.WriteString(", ")
		}
	}
	if tupleCols && len(cols) > 1 {
		b.WriteByte('(')
	}
	for i, c := range cols {
		if c == nil {
			return Engine[C]{err: fmt.Errorf("schema.%s: nil column ref %d", name, i)}
		}
		if i > 0 {
			b.WriteString(", ")
		}
		if qerr := sqllex.WriteQuotedBacktick(&b, c.ColumnName()); qerr != nil {
			return Engine[C]{err: fmt.Errorf("schema.%s: %w", name, qerr)}
		}
	}
	if tupleCols && len(cols) > 1 {
		b.WriteByte(')')
	}
	b.WriteByte(')')
	return Engine[C]{sql: b.String(), colRefs: slices.Clone(cols)}
}
func replacingEngine(name string, repl bool, zk, rep string, cols []EngineColRef) Engine[CapFinalizable] {
	var err error
	if len(cols) > 2 {
		err = fmt.Errorf("schema.%s: at most 2 columns allowed", name)
	} else if len(cols) >= 1 {
		err = validateCol(name, "version", chtype.Invalid, cols[0])
		if err == nil && len(cols) == 2 {
			err = validateCol(name, "is_deleted", chtype.UInt8, cols[1])
		}
	}
	return buildEngine[CapFinalizable](name, repl, zk, rep, false, cols, err)
}
func collapseEngine(name string, repl bool, zk, rep string, sign, ver EngineColRef) Engine[CapFinalizable] {
	err, cols := validateCol(name, "sign", chtype.Int8, sign), []EngineColRef{sign}
	if ver != nil {
		err, cols = cmp.Or(err, validateCol(name, "version", chtype.Invalid, ver)), append(cols, ver)
	}
	return buildEngine[CapFinalizable](name, repl, zk, rep, false, cols, err)
}

func Memory() Engine[CapPlain]              { return Engine[CapPlain]{sql: "Memory"} }
func View() Engine[CapPlain]                { return Engine[CapPlain]{sql: "View"} }
func NullEngine() Engine[CapPlain]          { return Engine[CapPlain]{sql: "Null"} }
func TinyLog() Engine[CapPlain]             { return Engine[CapPlain]{sql: "TinyLog"} }
func LogEngine() Engine[CapPlain]           { return Engine[CapPlain]{sql: "Log"} }
func StripeLog() Engine[CapPlain]           { return Engine[CapPlain]{sql: "StripeLog"} }
func MergeTree() Engine[CapMergeTree]       { return Engine[CapMergeTree]{sql: "MergeTree()"} }
func SharedMergeTree() Engine[CapMergeTree] { return Engine[CapMergeTree]{sql: "SharedMergeTree()"} }
func ReplicatedMergeTree(zk, rep string) Engine[CapMergeTree] {
	return buildEngine[CapMergeTree]("ReplicatedMergeTree", true, zk, rep, false, nil, nil)
}
func ReplacingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return replacingEngine("ReplacingMergeTree", false, "", "", cols)
}
func SharedReplacingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return replacingEngine("SharedReplacingMergeTree", false, "", "", cols)
}
func ReplicatedReplacingMergeTree(zk, rep string, cols ...EngineColRef) Engine[CapFinalizable] {
	return replacingEngine("ReplicatedReplacingMergeTree", true, zk, rep, cols)
}
func AggregatingMergeTree() Engine[CapFinalizable] {
	return Engine[CapFinalizable]{sql: "AggregatingMergeTree()"}
}
func SharedAggregatingMergeTree() Engine[CapFinalizable] {
	return Engine[CapFinalizable]{sql: "SharedAggregatingMergeTree()"}
}
func ReplicatedAggregatingMergeTree(zk, rep string) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("ReplicatedAggregatingMergeTree", true, zk, rep, false, nil, nil)
}
func CollapsingMergeTree(sign EngineColRef) Engine[CapFinalizable] {
	return collapseEngine("CollapsingMergeTree", false, "", "", sign, nil)
}
func SharedCollapsingMergeTree(sign EngineColRef) Engine[CapFinalizable] {
	return collapseEngine("SharedCollapsingMergeTree", false, "", "", sign, nil)
}
func ReplicatedCollapsingMergeTree(zk, rep string, sign EngineColRef) Engine[CapFinalizable] {
	return collapseEngine("ReplicatedCollapsingMergeTree", true, zk, rep, sign, nil)
}
func VersionedCollapsingMergeTree(sign, ver EngineColRef) Engine[CapFinalizable] {
	return collapseEngine("VersionedCollapsingMergeTree", false, "", "", sign, ver)
}
func SharedVersionedCollapsingMergeTree(sign, ver EngineColRef) Engine[CapFinalizable] {
	return collapseEngine("SharedVersionedCollapsingMergeTree", false, "", "", sign, ver)
}
func ReplicatedVersionedCollapsingMergeTree(zk, rep string, sign, ver EngineColRef) Engine[CapFinalizable] {
	return collapseEngine("ReplicatedVersionedCollapsingMergeTree", true, zk, rep, sign, ver)
}
func SummingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("SummingMergeTree", false, "", "", true, cols, nil)
}
func SharedSummingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("SharedSummingMergeTree", false, "", "", true, cols, nil)
}
func ReplicatedSummingMergeTree(zk, rep string, cols ...EngineColRef) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("ReplicatedSummingMergeTree", true, zk, rep, true, cols, nil)
}
func CoalescingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("CoalescingMergeTree", false, "", "", true, cols, nil)
}
func SharedCoalescingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("SharedCoalescingMergeTree", false, "", "", true, cols, nil)
}
func ReplicatedCoalescingMergeTree(zk, rep string, cols ...EngineColRef) Engine[CapFinalizable] {
	return buildEngine[CapFinalizable]("ReplicatedCoalescingMergeTree", true, zk, rep, true, cols, nil)
}
