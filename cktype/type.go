package cktype

// AnyType is the non-generic interface implemented by every typed ClickHouse
// column/parameter type descriptor (Type[T]).
type AnyType interface {
	SQL() string
	Valid() bool
}

// Type[T] is a lightweight, immutable ClickHouse type descriptor bound to Go
// carrier type T. Descriptor constructors live in package schema (e.g.
// schema.String(), schema.Decimal(20, 5), schema.DateTime64(3, "UTC")) so
// cktype holds pure Go value types with zero naming stutter and zero circularity.
type Type[T any] struct {
	sql string
}

// NewType constructs a Type[T] carrying the canonical ClickHouse type spelling.
// Prefer the validated constructors in package schema for application code.
func NewType[T any](canonicalSQL string) Type[T] {
	return Type[T]{sql: canonicalSQL}
}

// SQL returns the canonical ClickHouse SQL type declaration.
func (t Type[T]) SQL() string { return t.sql }

// Valid reports whether t carries a non-empty type declaration.
func (t Type[T]) Valid() bool { return t.sql != "" }

// String returns the canonical ClickHouse SQL type declaration.
func (t Type[T]) String() string { return t.sql }
