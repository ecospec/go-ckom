// Package stdsql adapts between database/sql and ckexec.
package stdsql

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"

	"github.com/ecospec/go-ckom/internal/chtype"
	"github.com/ecospec/go-ckom/query"
)

var (
	ErrUnsupportedValue = errors.New("stdsql: unsupported value")
	ErrNilExecutor      = errors.New("stdsql: nil ckexec.Executor")
	ErrClosed           = errors.New("stdsql: closed")
)

func Target(positional ...bool) query.CompileTarget { return query.StdSQLTarget(positional...) }

type Call struct {
	SQL  string
	Args []any
}

func Compile(plan query.CompiledPlan, positional ...bool) (Call, error) {
	usePos, args := len(positional) > 0 && positional[0], make([]any, len(plan.OrderedParams))
	for i, p := range plan.OrderedParams {
		v, err := toDriverArg(p.Value, p.Type, p.HTTPText)
		if err != nil {
			return Call{}, fmt.Errorf("stdsql.Compile: param %q: %w", p.Name, err)
		}
		if args[i] = sql.Named(p.Name, v); usePos {
			args[i] = v
		}
	}
	return Call{SQL: plan.Statement, Args: args}, nil
}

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
				return typedParamVal{desc: td}, nil
			}
			return nil, nil
		}
		if dv, ok := val.(driver.Valuer); ok && !td.Valid() {
			return dv, nil
		}
		if out, isSQL, ok, err := evalValuer(val, nil); ok {
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrUnsupportedValue, err)
			}
			if isSQL {
				return typedParamVal{desc: td, val: val, fallback: out}, nil
			}
			return typedParamVal{desc: td, val: out, fallback: out}, nil
		}
		if fb, ok, _ := scalarToDriverValue(val, false); ok {
			if _, isStr := fb.(string); td.Valid() || (isStr && val != fb) {
				return typedParamVal{desc: td, val: val, fallback: fb}, nil
			}
			return fb, nil
		}
		if rv := reflect.ValueOf(val); rv.Kind() == reflect.Pointer {
			if val = nil; !rv.IsNil() {
				val = rv.Elem().Interface()
			}
			continue
		}
		if httpText == "" && td.Valid() {
			httpText, _ = chtype.FormatHTTPParam(td, val)
		}
		if httpText != "" {
			return typedParamVal{desc: td, val: val, fallback: httpText}, nil
		}
		return nil, fmt.Errorf("%w: %T", ErrUnsupportedValue, val)
	}
}
