// Package ckadmin provides compile-only builders for ClickHouse table DDL
// (CREATE TABLE, DROP TABLE, ALTER TABLE ADD/DROP COLUMN), partition
// maintenance (DROP/DETACH/ATTACH PARTITION), lightweight deletes, OPTIMIZE,
// KILL QUERY, and explicit transaction statements returning query.CompiledPlan.
//
// DELETE statements enforce mandatory non-empty, non-omitted, non-tainted WHERE
// predicates and never execute network I/O directly.
package ckadmin
