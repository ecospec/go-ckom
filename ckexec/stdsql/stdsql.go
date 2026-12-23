// Package stdsql is the ONLY package in go-ckom that imports database/sql and
// database/sql/driver. It provides:
//
//  1. Target() & Compile(plan): zero-wrapper lowering of Layer 3 CompiledPlans
//     into database/sql SQL + []any (with SettingsInlineForced and "ckp_" prefix).
//  2. Wrap(db): wraps *sql.DB, *sql.Conn, or *sql.Tx as a ckexec.Executor (and
//     ckexec.BatchExecutor for *sql.DB), preserving ClickHouse WITH TOTALS via
//     rows.NextResultSet().
//  3. OpenDB(drv) & NewConnector(drv): adapts any ckexec.Executor into a standard
//     *sql.DB / driver.Connector implementing RowsNextResultSet (WITH TOTALS),
//     default Native insert-batch BeginTx, and opt-in WithSessionTransactions().
package stdsql

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"time"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/query"
)

// Sentinel errors returned by stdsql adapters and drivers.
var (
	ErrUnsupportedValue = errors.New("stdsql: unsupported value")
	ErrNilExecutor      = errors.New("stdsql: nil ckexec.Executor")
	ErrClosed           = errors.New("stdsql: closed")
)

// Target returns the database/sql-safe Layer 3 CompileTarget:
// SettingsInlineForced, "ckp_" parameter prefix, and ParamClickHouseNamedStd
// (or ParamPositionalQMark when positional is true).
func Target(positional ...bool) query.CompileTarget {
	return query.StdSQLTarget(positional...)
}

// Call holds lowered SQL and database/sql arguments ready for
// (*sql.DB).QueryContext / (*sql.DB).ExecContext.
type Call struct {
	SQL  string
	Args []any
}

// Compile lowers a Layer 3 query.CompiledPlan into database/sql arguments.
// Values implementing SQLValue() (such as cktype.Decimal, cktype.Nullable,
// cktype.Optional, cktype.Ticks64, cktype.UUID, cktype.Date, wide integers) are
// eagerly validated and wrapped in driver.Valuer.
func Compile(plan query.CompiledPlan, positional ...bool) (Call, error) {
	usePos := len(positional) > 0 && positional[0]
	args := make([]any, len(plan.OrderedParams))
	for i, p := range plan.OrderedParams {
		v, err := toDriverArg(p.Value, p.Type, p.HTTPText)
		if err != nil {
			return Call{}, fmt.Errorf("stdsql.Compile: param %q: %w", p.Name, err)
		}
		if usePos {
			args[i] = v
		} else {
			args[i] = sql.Named(p.Name, v)
		}
	}
	return Call{SQL: plan.Statement, Args: args}, nil
}

type staticValuer struct {
	val driver.Value
}

func (v staticValuer) Value() (driver.Value, error) { return v.val, nil }

// typedParamVal carries the exact ClickHouse TypeDesc and raw Go value for OpenDB
// while exposing a driver.Value fallback for external database/sql drivers.
type typedParamVal struct {
	desc     chtype.TypeDesc
	val      any
	fallback driver.Value
}

func (v typedParamVal) Value() (driver.Value, error) { return v.fallback, nil }

func toDriverArg(val any, td chtype.TypeDesc, httpText string) (any, error) {
	for {
		if val == nil {
			if td.Valid() {
				return typedParamVal{desc: td, val: nil, fallback: nil}, nil
			}
			return nil, nil
		}
		if dv, ok := val.(driver.Valuer); ok {
			if !td.Valid() {
				return dv, nil
			}
			out, err := dv.Value()
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnsupportedValue, err)
			}
			return typedParamVal{desc: td, val: out, fallback: out}, nil
		}
		if sv, ok := val.(interface{ SQLValue() (any, error) }); ok {
			out, err := sv.SQLValue()
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnsupportedValue, err)
			}
			if td.Valid() {
				return typedParamVal{desc: td, val: val, fallback: out}, nil
			}
			return staticValuer{val: out}, nil
		}

		var fallback driver.Value
		hasFallback := true
		switch v := val.(type) {
		case bool, int64, float64, string, []byte, time.Time:
			fallback = v
		case int:
			fallback = int64(v)
		case int8:
			fallback = int64(v)
		case int16:
			fallback = int64(v)
		case int32:
			fallback = int64(v)
		case uint8:
			fallback = int64(v)
		case uint16:
			fallback = int64(v)
		case uint32:
			fallback = int64(v)
		case uint:
			if uint64(v) <= math.MaxInt64 {
				fallback = int64(v)
			} else {
				fallback = strconv.FormatUint(uint64(v), 10)
			}
		case uint64:
			if v <= math.MaxInt64 {
				fallback = int64(v)
			} else {
				fallback = strconv.FormatUint(v, 10)
			}
		case float32:
			fallback = float64(v)
		default:
			hasFallback = false
		}
		if hasFallback {
			if td.Valid() {
				return typedParamVal{desc: td, val: val, fallback: fallback}, nil
			}
			if rv := reflect.ValueOf(val); rv.Type() == reflect.TypeFor[bool]() ||
				rv.Type() == reflect.TypeFor[int64]() ||
				rv.Type() == reflect.TypeFor[float64]() ||
				rv.Type() == reflect.TypeFor[string]() ||
				rv.Type() == reflect.TypeFor[[]byte]() ||
				rv.Type() == reflect.TypeFor[time.Time]() {
				return val, nil
			}
			if s, ok := fallback.(string); ok {
				return staticValuer{val: s}, nil
			}
			return fallback, nil
		}

		rv := reflect.ValueOf(val)
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				val = nil
				continue
			}
			val = rv.Elem().Interface()
			continue
		}

		text := httpText
		if text == "" && td.Valid() {
			if formatted, err := chtype.FormatHTTPParam(td, val); err == nil {
				text = formatted
			}
		}
		if text != "" {
			if td.Valid() {
				return typedParamVal{desc: td, val: val, fallback: text}, nil
			}
			return staticValuer{val: text}, nil
		}
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, val)
	}
}
