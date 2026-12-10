// Package cksql composes trusted SQL syntax with checked identifiers and bound values.
package cksql

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

// Raw embeds trusted SQL verbatim.
func Raw(sql string) ckom.Fragment { return ckom.RawFragment(sql) }

// Identifier validates and quotes one SQL identifier.
func Identifier(name string) ckom.Fragment { return ckom.IdentifierFragment(name) }

// QualifiedIdentifier validates and quotes each identifier segment.
func QualifiedIdentifier(parts ...string) ckom.Fragment {
	return ckom.QualifiedIdentifierFragment(parts...)
}

// Param binds a value with an explicit ClickHouse type.
func Param[T any](typ ckom.DataType[T], value T) ckom.Fragment {
	return ckom.TypedParamFragment(typ, value)
}

// Decimal binds a decimal value with the given precision and scale.
func Decimal(value cktype.Decimal, precision, scale uint8) ckom.Fragment {
	if _, err := cktype.NewDecimalSpec(precision, scale); err != nil {
		return invalid(err.Error())
	}
	return ckom.TypedParamFragment(ckom.Decimal(precision, scale), value)
}

// Join combines fragments with a separator of whitespace, commas, or parentheses.
func Join(sep string, items ...ckom.Fragment) ckom.Fragment {
	return ckom.JoinFragments(sep, items...)
}

// Keyword validates kw against ClickHouse's system.keywords catalog and embeds its canonical spelling.
func Keyword(kw string) ckom.Fragment {
	canonical, ok := lookupKeyword(kw)
	if !ok {
		return invalid(fmt.Sprintf("unknown ClickHouse keyword %q", kw))
	}
	return Raw(canonical)
}

// Clause builds a SQL clause starting with a validated ClickHouse keyword followed by space-separated fragments.
func Clause(kw string, items ...ckom.Fragment) ckom.Fragment {
	head := Keyword(kw)
	if len(items) == 0 {
		return head
	}
	return Join(" ", head, Join(" ", items...))
}

// Paren wraps space-separated fragments in parentheses.
func Paren(items ...ckom.Fragment) ckom.Fragment {
	if len(items) == 0 {
		return invalid("Paren requires at least one fragment")
	}
	return Join("", Raw("("), Join(" ", items...), Raw(")"))
}

// List joins fragments with ", ".
func List(items ...ckom.Fragment) ckom.Fragment {
	if len(items) == 0 {
		return invalid("List requires at least one fragment")
	}
	return Join(", ", items...)
}

// Alias appends an AS clause with a validated, quoted SQL identifier.
func Alias(fragment ckom.Fragment, alias string) ckom.Fragment {
	return Join("", fragment, Raw(" AS "), Identifier(alias))
}

// Literal embeds a Go value as a ClickHouse SQL literal using inferred type formatting.
func Literal(value any) ckom.Fragment {
	return ckom.ExprFragment(ckom.LiteralAny(value))
}

// Subquery embeds a parenthesized SELECT plan as a SQL fragment.
func Subquery(q ckom.AnyQuery) ckom.Fragment {
	return ckom.SubqueryFragment(q)
}

// Expr gives a fragment a typed expression result.
func Expr[T any](fragment ckom.Fragment, typ ckom.DataType[T]) ckom.Expr[T] {
	return ckom.RawExpr(fragment, typ)
}

// Bool gives a fragment a Boolean expression result.
func Bool(fragment ckom.Fragment) ckom.BoolExpr { return ckom.RawExpr(fragment, ckom.Bool()) }

// ValidateSingleStatement checks statement boundaries and removes trailing terminators.
func ValidateSingleStatement(stmt string) (string, error) {
	return ckom.ValidateSingleStatement(stmt)
}

func invalid(reason string) ckom.Fragment {
	// An invalid separator carries its diagnostic through the public compiler.
	return ckom.JoinFragments("cksql: " + reason)
}

// Build concatenates trusted string chunks, structured SQL, and inferred parameters.
func Build(parts ...any) ckom.Fragment {
	if len(parts) == 0 {
		return invalid("Build requires at least one part")
	}
	fragments := make([]ckom.Fragment, len(parts))
	for i, part := range parts {
		if sql, ok := part.(string); ok {
			fragments[i] = Raw(sql)
		} else {
			fragments[i] = interpolate(part)
		}
	}
	return Join("", fragments...)
}

func interpolate(value any) ckom.Fragment {
	switch v := value.(type) {
	case ckom.Fragment:
		return v
	case ckom.AnyQuery:
		return ckom.SubqueryFragment(v)
	case ckom.AnyExpr:
		return ckom.ExprFragment(v)
	case ckom.AnyColumn:
		return invalid("ephemeral columns are DDL-only")
	case ckom.TableRef:
		return tableRef(v)
	case *ckom.TableRef:
		if v == nil {
			return invalid("nil *TableRef")
		}
		return tableRef(*v)
	case interface{ Ref() ckom.TableRef }:
		rv := reflect.ValueOf(v)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			return invalid("nil table or view reference")
		}
		ref := v.Ref()
		if named, ok := v.(interface{ Name() string }); ok {
			if name := named.Name(); name != "" && name != ref.Name {
				return Join("", tableRef(ref), Raw(" AS "), Identifier(name))
			}
		}
		return tableRef(ref)
	case ckom.TableFunction:
		return tableFunction(v)
	case *ckom.TableFunction:
		if v == nil {
			return invalid("nil table function")
		}
		return tableFunction(*v)
	case ckom.AnyTable:
		// ModifiedTable exposes its underlying source through the embedded field.
		source := reflect.Indirect(reflect.ValueOf(v))
		if !source.IsValid() {
			return invalid("nil table reference")
		}
		if typ := source.Type(); typ.PkgPath() == "github.com/MunMunMiao/go-ckom" && strings.HasPrefix(typ.Name(), "ModifiedTable[") {
			return interpolate(source.FieldByName("TableSource").Interface())
		}
		return invalid("unsupported table reference")
	case ckom.Relation:
		return invalid("unsupported relation; use Query.With or FromCTE for CTEs")
	case nil:
		return invalid("nil cannot infer a ClickHouse type")
	default:
		return ckom.ParamFragment(value)
	}
}

func tableRef(ref ckom.TableRef) ckom.Fragment {
	if ref.Database == "" {
		return Identifier(ref.Name)
	}
	return QualifiedIdentifier(ref.Database, ref.Name)
}

func tableFunction(tf ckom.TableFunction) ckom.Fragment {
	compiled, err := ckom.FromTableFn(tf).Select(ckom.LiteralAny(1)).ToSQL()
	if err != nil {
		return invalid("invalid table function: " + err.Error())
	}
	if len(compiled.Params) != 0 {
		return invalid("parameterized table functions require ckom.FromTableFn")
	}
	return tableFunctionSource(compiled.Statement)
}

func tableFunctionSource(statement string) ckom.Fragment {
	const prefix = "SELECT 1 FROM "
	sql, ok := strings.CutPrefix(statement, prefix)
	if !ok || sql == "" {
		return invalid("could not render table function source")
	}
	return Raw(sql)
}
