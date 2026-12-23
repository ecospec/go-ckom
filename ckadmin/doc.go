// Package ckadmin provides compile-only builders for ClickHouse mutations,
// lightweight deletes, OPTIMIZE, partition maintenance, KILL QUERY, and
// explicit transaction statements returning query.CompiledPlan.
//
// DELETE and UPDATE statements enforce mandatory non-empty, non-omitted,
// non-tainted WHERE predicates and never execute network I/O directly.
package ckadmin
