// Package ckadmin compiles the ClickHouse statements that manage a server
// and its objects: databases, views, dictionaries and functions, ALTER TABLE,
// lightweight DELETE and UPDATE, table maintenance, introspection, access
// control, transactions, and backups.
//
// The functions compile only. Send a CompiledDDL with Client.Exec and a
// CompiledQuery with Client.ExecCompiled.
//
// DELETE, UPDATE, their ALTER TABLE forms, and KILL require a complete WHERE
// predicate. They return an error when an optional helper such as InOpt
// omitted part of it, because a SELECT would skip that part and these
// statements would then affect more than the caller asked for.
package ckadmin
