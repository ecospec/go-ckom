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
	Cluster     string
	Database    string
	Table       string
	ShardingKey expr.AnyExpr
	PolicyName  string
}

func Distributed[C Cap](local Engine[C], cfg DistConfig) Engine[C] {
	if cfg.Cluster == "" || cfg.Table == "" {
		return Engine[C]{err: fmt.Errorf("schema.Distributed: cluster and table are required")}
	}
	var b strings.Builder
	err := local.err
	write3(&b, "Distributed(", sqllex.QuoteSQLString(cfg.Cluster), ", ")
	write3(&b, sqllex.QuoteSQLString(cfg.Database), ", ", sqllex.QuoteSQLString(cfg.Table))
	if cfg.ShardingKey != nil {
		s, rerr := renderInlineUnqualified(cfg.ShardingKey.ExprAST())
		err = cmp.Or(err, rerr)
		write2(&b, ", ", s)
	}
	if cfg.PolicyName != "" {
		write2(&b, ", ", sqllex.QuoteSQLString(cfg.PolicyName))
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
	case chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64, chtype.Int128, chtype.Int256, chtype.UInt8, chtype.UInt16, chtype.UInt32, chtype.UInt64, chtype.UInt128, chtype.UInt256, chtype.Date, chtype.Date32, chtype.DateTime, chtype.DateTime32, chtype.DateTime64:
		return nil
	}
	return fmt.Errorf("schema.%s: version column %q has unsupported type %s (must be integer or Date/DateTime)", engineName, c.ColumnName(), c.TypeDesc().Format())
}
func buildEngine[C Cap](name string, replicated bool, zkPath, replica string, tupleCols bool, cols []EngineColRef, err error) Engine[C] {
	if err != nil {
		return Engine[C]{err: err}
	}
	var b strings.Builder
	b.Grow(len(name) + 2 + len(cols)*16)
	write2(&b, name, "(")
	if replicated {
		write3(&b, sqllex.QuoteSQLString(zkPath), ", ", sqllex.QuoteSQLString(replica))
		writeIf(&b, len(cols) > 0, ", ")
	}
	wrap := tupleCols && len(cols) > 1
	writeIf(&b, wrap, "(")
	for i, c := range cols {
		if c == nil {
			return Engine[C]{err: fmt.Errorf("schema.%s: engine column reference %d is nil", name, i)}
		}
		writeSep(&b, i, ", ")
		if qerr := sqllex.WriteQuotedBacktick(&b, c.ColumnName()); qerr != nil {
			return Engine[C]{err: fmt.Errorf("schema.%s: %w", name, qerr)}
		}
	}
	writeIf(&b, wrap, ")")
	b.WriteByte(')')
	return Engine[C]{sql: b.String(), colRefs: slices.Clone(cols)}
}
func replacingEngine(name string, repl bool, zkPath, replica string, cols []EngineColRef) Engine[CapFinalizable] {
	var err error
	if len(cols) > 2 {
		err = fmt.Errorf("schema.%s: accepts at most 2 columns (ver, is_deleted), got %d", name, len(cols))
	} else if len(cols) >= 1 {
		err = validateCol(name, "version", chtype.Invalid, cols[0])
		if err == nil && len(cols) == 2 {
			err = validateCol(name, "is_deleted", chtype.UInt8, cols[1])
		}
	}
	return buildEngine[CapFinalizable](name, repl, zkPath, replica, false, cols, err)
}
func collapseEngine(name string, repl bool, zkPath, replica string, sign EngineColRef, hasVer bool, ver EngineColRef) Engine[CapFinalizable] {
	err, cols := validateCol(name, "sign", chtype.Int8, sign), []EngineColRef{sign}
	if hasVer {
		err, cols = cmp.Or(err, validateCol(name, "version", chtype.Invalid, ver)), append(cols, ver)
	}
	return buildEngine[CapFinalizable](name, repl, zkPath, replica, false, cols, err)
}

func Memory() Engine[CapPlain]                                        { return Engine[CapPlain]{sql: "Memory"} }
func View() Engine[CapPlain]                                          { return Engine[CapPlain]{sql: "View"} }
func NullEngine() Engine[CapPlain]                                    { return Engine[CapPlain]{sql: "Null"} }
func TinyLog() Engine[CapPlain]                                       { return Engine[CapPlain]{sql: "TinyLog"} }
func LogEngine() Engine[CapPlain]                                     { return Engine[CapPlain]{sql: "Log"} }
func StripeLog() Engine[CapPlain]                                     { return Engine[CapPlain]{sql: "StripeLog"} }
func MergeTree() Engine[CapMergeTree]                                 { return Engine[CapMergeTree]{sql: "MergeTree()"} }
func SharedMergeTree() Engine[CapMergeTree]                           { return Engine[CapMergeTree]{sql: "SharedMergeTree()"} }
func ReplicatedMergeTree(zkPath, replica string) Engine[CapMergeTree] { return buildEngine[CapMergeTree]("ReplicatedMergeTree", true, zkPath, replica, false, nil, nil) }
func ReplacingMergeTree(cols ...EngineColRef) Engine[CapFinalizable]                                           { return replacingEngine("ReplacingMergeTree", false, "", "", cols) }
func SharedReplacingMergeTree(cols ...EngineColRef) Engine[CapFinalizable]                                     { return replacingEngine("SharedReplacingMergeTree", false, "", "", cols) }
func ReplicatedReplacingMergeTree(zkPath, replica string, cols ...EngineColRef) Engine[CapFinalizable]         { return replacingEngine("ReplicatedReplacingMergeTree", true, zkPath, replica, cols) }
func AggregatingMergeTree() Engine[CapFinalizable]                                                             { return Engine[CapFinalizable]{sql: "AggregatingMergeTree()"} }
func SharedAggregatingMergeTree() Engine[CapFinalizable]                                                       { return Engine[CapFinalizable]{sql: "SharedAggregatingMergeTree()"} }
func ReplicatedAggregatingMergeTree(zkPath, replica string) Engine[CapFinalizable]                             { return buildEngine[CapFinalizable]("ReplicatedAggregatingMergeTree", true, zkPath, replica, false, nil, nil) }
func CollapsingMergeTree(sign EngineColRef) Engine[CapFinalizable]                                             { return collapseEngine("CollapsingMergeTree", false, "", "", sign, false, nil) }
func SharedCollapsingMergeTree(sign EngineColRef) Engine[CapFinalizable]                                       { return collapseEngine("SharedCollapsingMergeTree", false, "", "", sign, false, nil) }
func ReplicatedCollapsingMergeTree(zkPath, replica string, sign EngineColRef) Engine[CapFinalizable]           { return collapseEngine("ReplicatedCollapsingMergeTree", true, zkPath, replica, sign, false, nil) }
func VersionedCollapsingMergeTree(sign, ver EngineColRef) Engine[CapFinalizable]                               { return collapseEngine("VersionedCollapsingMergeTree", false, "", "", sign, true, ver) }
func SharedVersionedCollapsingMergeTree(sign, ver EngineColRef) Engine[CapFinalizable]                         { return collapseEngine("SharedVersionedCollapsingMergeTree", false, "", "", sign, true, ver) }
func ReplicatedVersionedCollapsingMergeTree(zkPath, replica string, sign, ver EngineColRef) Engine[CapFinalizable] { return collapseEngine("ReplicatedVersionedCollapsingMergeTree", true, zkPath, replica, sign, true, ver) }
func SummingMergeTree(cols ...EngineColRef) Engine[CapFinalizable]                                             { return buildEngine[CapFinalizable]("SummingMergeTree", false, "", "", true, cols, nil) }
func SharedSummingMergeTree(cols ...EngineColRef) Engine[CapFinalizable]                                       { return buildEngine[CapFinalizable]("SharedSummingMergeTree", false, "", "", true, cols, nil) }
func ReplicatedSummingMergeTree(zkPath, replica string, cols ...EngineColRef) Engine[CapFinalizable]           { return buildEngine[CapFinalizable]("ReplicatedSummingMergeTree", true, zkPath, replica, true, cols, nil) }
func CoalescingMergeTree(cols ...EngineColRef) Engine[CapFinalizable]                                          { return buildEngine[CapFinalizable]("CoalescingMergeTree", false, "", "", true, cols, nil) }
func SharedCoalescingMergeTree(cols ...EngineColRef) Engine[CapFinalizable]                                    { return buildEngine[CapFinalizable]("SharedCoalescingMergeTree", false, "", "", true, cols, nil) }
func ReplicatedCoalescingMergeTree(zkPath, replica string, cols ...EngineColRef) Engine[CapFinalizable]        { return buildEngine[CapFinalizable]("ReplicatedCoalescingMergeTree", true, zkPath, replica, true, cols, nil) }
