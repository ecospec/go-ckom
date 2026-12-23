// Package schema provides pure declarative ClickHouse table definitions, clean
// type descriptor constructors, open capability-tagged engines, column write/read
// role enforcement, and deterministic DDL generation.
// It has zero dependency on query, ckexec, networking, database/sql, log/slog, or unsafe.
package schema

import (
	"fmt"
	"strings"

	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/internal/ast"
	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/internal/sqllex"
)

// Cap is the 3-tier ClickHouse table capability tag controlling compile-time
// legality of FINAL, PREWHERE, and SAMPLE.
type Cap interface {
	capMarker()
}

// CapPlain marks non-MergeTree engines (Memory, View, MaterializedView, Log, Null).
// Rejects FINAL, PREWHERE, and SAMPLE at compile time.
type CapPlain struct{}

func (CapPlain) capMarker() {}

// CapMergeTree marks MergeTree-family engines supporting PREWHERE and SAMPLE
// (MergeTree, SharedMergeTree, ReplicatedMergeTree, Distributed[CapMergeTree]).
// Rejects FINAL at compile time.
type CapMergeTree struct{}

func (CapMergeTree) capMarker() {}

// CapFinalizable marks MergeTree-family engines supporting PREWHERE, SAMPLE, AND FINAL
// (Replacing*, SharedReplacing*, Aggregating*, Collapsing*, Summing*, Coalescing*,
// Distributed[CapFinalizable]).
type CapFinalizable struct{}

func (CapFinalizable) capMarker() {}

// MergeTreeCap constrains functions requiring MergeTree-family capabilities (PREWHERE, SAMPLE).
type MergeTreeCap interface {
	Cap
	CapMergeTree | CapFinalizable
}

// FinalizableCap constrains functions requiring FINAL deduplication/merge support.
type FinalizableCap interface {
	Cap
	CapFinalizable
}

// EngineColRef is implemented by typed schema columns (Col[T], ComputedCol[T])
// so engine definitions validate column ownership and type compatibility at schema build time.
type EngineColRef interface {
	ColumnName() string
	TypeDesc() chtype.TypeDesc
	columnSourceID() uint64
}

// Engine is an open, capability-tagged ClickHouse table engine descriptor.
// Any custom or future ClickHouse engine can be constructed via CustomEngine[C].
type Engine[C Cap] struct {
	sql     string
	colRefs []EngineColRef
	err     error
}

// EngineSQL returns the ClickHouse `ENGINE = ...` clause SQL.
func (e Engine[C]) EngineSQL() string { return e.sql }

// CustomEngine constructs an open Engine[C] for any future or specialized ClickHouse engine.
func CustomEngine[C Cap](engineSQL string, colRefs ...EngineColRef) Engine[C] {
	if strings.TrimSpace(engineSQL) == "" {
		return Engine[C]{err: fmt.Errorf("schema.CustomEngine: engine SQL must not be empty")}
	}
	return Engine[C]{sql: engineSQL, colRefs: append([]EngineColRef(nil), colRefs...)}
}

// DistConfig configures a ClickHouse Distributed(...) table engine.
type DistConfig struct {
	Cluster     string
	Database    string
	Table       string
	ShardingKey expr.AnyExpr
	PolicyName  string
}

// Distributed wraps a local Engine[C] in ClickHouse Distributed(...) while
// preserving the EXACT capability tag C — so dev ReplacingMergeTree and prod
// Distributed(SharedReplacingMergeTree, ...) share the identical Go type Engine[CapFinalizable].
func Distributed[C Cap](local Engine[C], cfg DistConfig) Engine[C] {
	if cfg.Cluster == "" || cfg.Table == "" {
		return Engine[C]{err: fmt.Errorf("schema.Distributed: cluster and table are required")}
	}
	parts := []string{
		sqllex.QuoteSQLString(cfg.Cluster),
		sqllex.QuoteSQLString(cfg.Database),
		sqllex.QuoteSQLString(cfg.Table),
	}
	err := local.err
	if cfg.ShardingKey != nil {
		rc := ast.NewRenderContext(ast.ParamInlineLiteral, "")
		rc.UnqualifiedCols = true
		var b strings.Builder
		cfg.ShardingKey.ExprAST().Render(rc, &b)
		if err == nil && rc.Err != nil {
			err = rc.Err
		}
		parts = append(parts, b.String())
	}
	if cfg.PolicyName != "" {
		parts = append(parts, sqllex.QuoteSQLString(cfg.PolicyName))
	}
	return Engine[C]{
		sql:     fmt.Sprintf("Distributed(%s)", strings.Join(parts, ", ")),
		colRefs: append([]EngineColRef(nil), local.colRefs...),
		err:     err,
	}
}

func formatColList(cols []EngineColRef) (string, error) {
	parts := make([]string, len(cols))
	for i, c := range cols {
		if c == nil {
			return "", fmt.Errorf("schema: engine column reference %d is nil", i)
		}
		q, err := sqllex.QuoteBacktick(c.ColumnName())
		if err != nil {
			return "", err
		}
		parts[i] = q
	}
	return strings.Join(parts, ", "), nil
}

func validateVersionCol(engineName string, c EngineColRef) error {
	if c == nil {
		return fmt.Errorf("schema.%s: version column is nil", engineName)
	}
	k := chtype.UnwrapValueType(c.TypeDesc()).Kind()
	switch k {
	case chtype.Int8, chtype.Int16, chtype.Int32, chtype.Int64, chtype.Int128, chtype.Int256,
		chtype.UInt8, chtype.UInt16, chtype.UInt32, chtype.UInt64, chtype.UInt128, chtype.UInt256,
		chtype.Date, chtype.Date32, chtype.DateTime, chtype.DateTime32, chtype.DateTime64:
		return nil
	default:
		return fmt.Errorf("schema.%s: version column %q has unsupported type %s (must be integer or Date/DateTime)", engineName, c.ColumnName(), c.TypeDesc().Format())
	}
}

func validateIsDeletedCol(engineName string, c EngineColRef) error {
	if c == nil {
		return fmt.Errorf("schema.%s: is_deleted column is nil", engineName)
	}
	if chtype.UnwrapValueType(c.TypeDesc()).Kind() != chtype.UInt8 {
		return fmt.Errorf("schema.%s: is_deleted column %q has type %s, expected UInt8", engineName, c.ColumnName(), c.TypeDesc().Format())
	}
	return nil
}

func validateSignCol(engineName string, c EngineColRef) error {
	if c == nil {
		return fmt.Errorf("schema.%s: sign column is required", engineName)
	}
	if chtype.UnwrapValueType(c.TypeDesc()).Kind() != chtype.Int8 {
		return fmt.Errorf("schema.%s: sign column %q has type %s, expected Int8", engineName, c.ColumnName(), c.TypeDesc().Format())
	}
	return nil
}

func validateReplacingCols(engineName string, cols []EngineColRef) error {
	if len(cols) > 2 {
		return fmt.Errorf("schema.%s: accepts at most 2 columns (ver, is_deleted), got %d", engineName, len(cols))
	}
	if len(cols) >= 1 {
		if err := validateVersionCol(engineName, cols[0]); err != nil {
			return err
		}
	}
	if len(cols) == 2 {
		if err := validateIsDeletedCol(engineName, cols[1]); err != nil {
			return err
		}
	}
	return nil
}

// CapPlain engines.

func Memory() Engine[CapPlain]     { return Engine[CapPlain]{sql: "Memory"} }
func View() Engine[CapPlain]       { return Engine[CapPlain]{sql: "View"} }
func NullEngine() Engine[CapPlain] { return Engine[CapPlain]{sql: "Null"} }
func TinyLog() Engine[CapPlain]    { return Engine[CapPlain]{sql: "TinyLog"} }
func LogEngine() Engine[CapPlain]  { return Engine[CapPlain]{sql: "Log"} }
func StripeLog() Engine[CapPlain]  { return Engine[CapPlain]{sql: "StripeLog"} }

// CapMergeTree engines.

func MergeTree() Engine[CapMergeTree]       { return Engine[CapMergeTree]{sql: "MergeTree()"} }
func SharedMergeTree() Engine[CapMergeTree] { return Engine[CapMergeTree]{sql: "SharedMergeTree()"} }

func ReplicatedMergeTree(zkPath, replica string) Engine[CapMergeTree] {
	return Engine[CapMergeTree]{
		sql: fmt.Sprintf("ReplicatedMergeTree(%s, %s)", sqllex.QuoteSQLString(zkPath), sqllex.QuoteSQLString(replica)),
	}
}

// CapFinalizable engines.

func buildReplacing(name string, verAndIsDeleted []EngineColRef) Engine[CapFinalizable] {
	if err := validateReplacingCols(name, verAndIsDeleted); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	colsSQL, err := formatColList(verAndIsDeleted)
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("%s(%s)", name, colsSQL),
		colRefs: append([]EngineColRef(nil), verAndIsDeleted...),
	}
}

func ReplacingMergeTree(verAndIsDeleted ...EngineColRef) Engine[CapFinalizable] {
	return buildReplacing("ReplacingMergeTree", verAndIsDeleted)
}

func SharedReplacingMergeTree(verAndIsDeleted ...EngineColRef) Engine[CapFinalizable] {
	return buildReplacing("SharedReplacingMergeTree", verAndIsDeleted)
}

func ReplicatedReplacingMergeTree(zkPath, replica string, verAndIsDeleted ...EngineColRef) Engine[CapFinalizable] {
	if err := validateReplacingCols("ReplicatedReplacingMergeTree", verAndIsDeleted); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	args := []string{sqllex.QuoteSQLString(zkPath), sqllex.QuoteSQLString(replica)}
	for _, c := range verAndIsDeleted {
		q, err := sqllex.QuoteBacktick(c.ColumnName())
		if err != nil {
			return Engine[CapFinalizable]{err: err}
		}
		args = append(args, q)
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("ReplicatedReplacingMergeTree(%s)", strings.Join(args, ", ")),
		colRefs: append([]EngineColRef(nil), verAndIsDeleted...),
	}
}

func AggregatingMergeTree() Engine[CapFinalizable] {
	return Engine[CapFinalizable]{sql: "AggregatingMergeTree()"}
}

func SharedAggregatingMergeTree() Engine[CapFinalizable] {
	return Engine[CapFinalizable]{sql: "SharedAggregatingMergeTree()"}
}

func ReplicatedAggregatingMergeTree(zkPath, replica string) Engine[CapFinalizable] {
	return Engine[CapFinalizable]{
		sql: fmt.Sprintf("ReplicatedAggregatingMergeTree(%s, %s)", sqllex.QuoteSQLString(zkPath), sqllex.QuoteSQLString(replica)),
	}
}

func buildCollapsing(name string, sign EngineColRef) Engine[CapFinalizable] {
	if err := validateSignCol(name, sign); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	q, err := sqllex.QuoteBacktick(sign.ColumnName())
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("%s(%s)", name, q),
		colRefs: []EngineColRef{sign},
	}
}

func CollapsingMergeTree(sign EngineColRef) Engine[CapFinalizable] {
	return buildCollapsing("CollapsingMergeTree", sign)
}

func SharedCollapsingMergeTree(sign EngineColRef) Engine[CapFinalizable] {
	return buildCollapsing("SharedCollapsingMergeTree", sign)
}

func ReplicatedCollapsingMergeTree(zkPath, replica string, sign EngineColRef) Engine[CapFinalizable] {
	if err := validateSignCol("ReplicatedCollapsingMergeTree", sign); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	q, err := sqllex.QuoteBacktick(sign.ColumnName())
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("ReplicatedCollapsingMergeTree(%s, %s, %s)", sqllex.QuoteSQLString(zkPath), sqllex.QuoteSQLString(replica), q),
		colRefs: []EngineColRef{sign},
	}
}

func buildVersionedCollapsing(name string, sign, ver EngineColRef) Engine[CapFinalizable] {
	if err := validateSignCol(name, sign); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	if err := validateVersionCol(name, ver); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	qs, err := sqllex.QuoteBacktick(sign.ColumnName())
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	qv, err := sqllex.QuoteBacktick(ver.ColumnName())
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("%s(%s, %s)", name, qs, qv),
		colRefs: []EngineColRef{sign, ver},
	}
}

func VersionedCollapsingMergeTree(sign, ver EngineColRef) Engine[CapFinalizable] {
	return buildVersionedCollapsing("VersionedCollapsingMergeTree", sign, ver)
}

func SharedVersionedCollapsingMergeTree(sign, ver EngineColRef) Engine[CapFinalizable] {
	return buildVersionedCollapsing("SharedVersionedCollapsingMergeTree", sign, ver)
}

func ReplicatedVersionedCollapsingMergeTree(zkPath, replica string, sign, ver EngineColRef) Engine[CapFinalizable] {
	if err := validateSignCol("ReplicatedVersionedCollapsingMergeTree", sign); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	if err := validateVersionCol("ReplicatedVersionedCollapsingMergeTree", ver); err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	qs, err := sqllex.QuoteBacktick(sign.ColumnName())
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	qv, err := sqllex.QuoteBacktick(ver.ColumnName())
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("ReplicatedVersionedCollapsingMergeTree(%s, %s, %s, %s)", sqllex.QuoteSQLString(zkPath), sqllex.QuoteSQLString(replica), qs, qv),
		colRefs: []EngineColRef{sign, ver},
	}
}

func formatEngineColTuple(cols []EngineColRef) (string, error) {
	if len(cols) == 0 {
		return "", nil
	}
	colsSQL, err := formatColList(cols)
	if err != nil {
		return "", err
	}
	if len(cols) > 1 {
		return "(" + colsSQL + ")", nil
	}
	return colsSQL, nil
}

func buildColListEngine(name string, cols []EngineColRef) Engine[CapFinalizable] {
	colsSQL, err := formatEngineColTuple(cols)
	if err != nil {
		return Engine[CapFinalizable]{err: err}
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("%s(%s)", name, colsSQL),
		colRefs: append([]EngineColRef(nil), cols...),
	}
}

func buildReplicatedColListEngine(name, zkPath, replica string, cols []EngineColRef) Engine[CapFinalizable] {
	args := []string{sqllex.QuoteSQLString(zkPath), sqllex.QuoteSQLString(replica)}
	if len(cols) > 0 {
		colsSQL, err := formatEngineColTuple(cols)
		if err != nil {
			return Engine[CapFinalizable]{err: fmt.Errorf("schema.%s: %w", name, err)}
		}
		args = append(args, colsSQL)
	}
	return Engine[CapFinalizable]{
		sql:     fmt.Sprintf("%s(%s)", name, strings.Join(args, ", ")),
		colRefs: append([]EngineColRef(nil), cols...),
	}
}

func SummingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildColListEngine("SummingMergeTree", cols)
}

func SharedSummingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildColListEngine("SharedSummingMergeTree", cols)
}

func ReplicatedSummingMergeTree(zkPath, replica string, cols ...EngineColRef) Engine[CapFinalizable] {
	return buildReplicatedColListEngine("ReplicatedSummingMergeTree", zkPath, replica, cols)
}

func CoalescingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildColListEngine("CoalescingMergeTree", cols)
}

func SharedCoalescingMergeTree(cols ...EngineColRef) Engine[CapFinalizable] {
	return buildColListEngine("SharedCoalescingMergeTree", cols)
}

func ReplicatedCoalescingMergeTree(zkPath, replica string, cols ...EngineColRef) Engine[CapFinalizable] {
	return buildReplicatedColListEngine("ReplicatedCoalescingMergeTree", zkPath, replica, cols)
}
