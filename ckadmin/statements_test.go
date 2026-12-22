package ckadmin

import (
	"strings"
	"testing"

	ckom "github.com/ecospec/go-ckom"
	"github.com/ecospec/go-ckom/cktype"
)

func TestDDLStatementsDatabasesViewsDictsFuncs(t *testing.T) {
	// Databases
	q, err := CompileCreateDatabase("analytics", DatabaseOptions{
		IfNotExists: true,
		OnCluster:   "c1",
		Engine:      ckom.NewCustomEngine("Atomic"),
		Comment:     "main db",
	})
	if err != nil || q.Statement != "CREATE DATABASE IF NOT EXISTS `analytics` ON CLUSTER `c1` ENGINE = Atomic COMMENT 'main db'" {
		t.Fatalf("unexpected CREATE DATABASE: %q, %v", q.Statement, err)
	}
	q, err = CompileAlterDatabase("analytics", AlterDatabaseOptions{
		OnCluster: "c1",
		Settings:  []ckom.Setting{ckom.SettingKV("default_table_engine", "MergeTree")},
	})
	if err != nil || !strings.Contains(q.Statement, "ALTER DATABASE `analytics` ON CLUSTER `c1` MODIFY SETTING default_table_engine = 'MergeTree'") {
		t.Fatalf("unexpected ALTER DATABASE: %q, %v", q.Statement, err)
	}
	q, err = CompileDropDatabase("analytics", ckom.DropOptions{IfExists: true, Sync: true, OnCluster: "c1"})
	if err != nil || q.Statement != "DROP DATABASE IF EXISTS `analytics` ON CLUSTER `c1` SYNC" {
		t.Fatalf("unexpected DROP DATABASE: %q, %v", q.Statement, err)
	}

	// Views
	q, err = CompileCreateViewIn("analytics", "v1", ViewOptions{
		OrReplace: true,
		Select:    ckom.Select(ckom.Literal(ckom.Int64(), 1)),
		Comment:   "my view",
	})
	if err != nil || !strings.Contains(q.Statement, "CREATE OR REPLACE VIEW `analytics`.`v1`\nAS SELECT 1\nCOMMENT 'my view'") {
		t.Fatalf("unexpected CREATE VIEW: %q, %v", q.Statement, err)
	}
	q, err = CompileRefreshView(ckom.TableRef{Database: "analytics", Name: "v1"})
	if err != nil || q.Statement != "SYSTEM REFRESH VIEW `analytics`.`v1`" {
		t.Fatalf("unexpected REFRESH VIEW: %q, %v", q.Statement, err)
	}
	q, err = CompileDropView(ckom.TableRef{Database: "analytics", Name: "v1"}, ckom.DropOptions{IfExists: true, Sync: true})
	if err != nil || q.Statement != "DROP VIEW IF EXISTS `analytics`.`v1` SYNC" {
		t.Fatalf("unexpected DROP VIEW: %q, %v", q.Statement, err)
	}

	// Dictionaries
	q, err = CompileCreateDictionaryIn("analytics", "dict1", DictionaryOptions{
		OrReplace: true,
		Attributes: []DictionaryAttribute{
			{Name: "id", Type: ckom.UInt64(), Hierarchical: true},
			{Name: "name", Type: ckom.String(), Default: "n/a", HasDefault: true, Injective: true},
		},
		PrimaryKey:  []string{"id"},
		SourceName:  "CLICKHOUSE",
		SourceArgs:  []ckom.Setting{ckom.SettingKV("table", "src"), ckom.SettingKV("db", "analytics")},
		LifetimeMin: 10,
		LifetimeMax: 60,
		LayoutName:  "FLAT",
		Settings:    []ckom.Setting{ckom.SettingKV("dictionary_use_async_executor", 1)},
		Comment:     "lookup",
	})
	if err != nil || !strings.Contains(q.Statement, "CREATE OR REPLACE DICTIONARY `analytics`.`dict1`") ||
		!strings.Contains(q.Statement, "SOURCE(CLICKHOUSE(") || !strings.Contains(q.Statement, "LAYOUT(FLAT())") {
		t.Fatalf("unexpected CREATE DICTIONARY: %q, %v", q.Statement, err)
	}
	q, err = CompileDropDictionary(ckom.TableRef{Database: "analytics", Name: "dict1"}, ckom.DropOptions{IfExists: true})
	if err != nil || q.Statement != "DROP DICTIONARY IF EXISTS `analytics`.`dict1`" {
		t.Fatalf("unexpected DROP DICTIONARY: %q, %v", q.Statement, err)
	}

	// Functions
	q, err = CompileCreateFunction("add_one", []string{"x"}, ckom.FuncExpr[int64]("plus", ckom.Column("x", ckom.Int64()), ckom.Literal(ckom.Int64(), 1)), FunctionOptions{OrReplace: true})
	if err != nil || q.Statement != "CREATE OR REPLACE FUNCTION `add_one` AS (x) -> plus(`x`, 1)" {
		t.Fatalf("unexpected CREATE FUNCTION: %q, %v", q.Statement, err)
	}
	q, err = CompileDropFunction("add_one", ckom.DropOptions{IfExists: true})
	if err != nil || q.Statement != "DROP FUNCTION IF EXISTS `add_one`" {
		t.Fatalf("unexpected DROP FUNCTION: %q, %v", q.Statement, err)
	}
}

func TestDDLStatementsAlterTableAndDML(t *testing.T) {
	ref := ckom.TableRef{Database: "db", Name: "events"}
	id := ckom.Column("id", ckom.UInt64())
	ts := ckom.Column("ts", ckom.DateTime())
	extra := ckom.Column("extra", ckom.String()).Default("ok")

	actions := []AlterTableAction{
		AlterAddColumn{Column: extra, IfNotExists: true, After: "id"},
		AlterDropColumn{Name: "old_col", IfExists: true},
		AlterModifyColumn{Column: ckom.Column("extra", ckom.String()).Default("v2"), IfExists: true},
		AlterModifyColumn{ColumnName: "extra", Remove: "COMMENT"},
		AlterRenameColumn{From: "a", To: "b", IfExists: true},
		AlterClearColumn{Name: "b", InPartition: "202601", IfExists: true},
		AlterCommentColumn{Name: "b", Comment: "note", IfExists: true},
		AlterAddIndex{Index: ckom.Index("ix", id, "minmax", 1), IfNotExists: true, First: true},
		AlterDropIndex{Name: "ix", IfExists: true},
		AlterMaterializeIndex{Name: "ix", InPartition: "202601", IfExists: true},
		AlterClearIndex{Name: "ix", InPartition: "202601", IfExists: true},
		AlterAddProjection{Projection: ckom.ProjectionDef{Name: "p", Select: ckom.Select(ckom.RawExpr[uint64](ckom.IdentifierFragment("id")))}, IfNotExists: true},
		AlterDropProjection{Name: "p", IfExists: true},
		AlterMaterializeProjection{Name: "p", InPartition: "202601", IfExists: true},
		AlterClearProjection{Name: "p", InPartition: "202601", IfExists: true},
		AlterAddConstraint{Constraint: ckom.CheckConstraint("c1", ckom.GtExpr(id, ckom.Literal(ckom.UInt64(), 0))), IfNotExists: true},
		AlterDropConstraint{Name: "c1", IfExists: true},
		AlterAddStatistics{Columns: []string{"id"}, Types: []string{"tdigest"}, IfNotExists: true},
		AlterModifyStatistics{Columns: []string{"id"}, Types: []string{"uniq"}},
		AlterDropStatistics{Columns: []string{"id"}, IfExists: true},
		AlterMaterializeStatistics{Columns: []string{"id"}, InPartition: "202601", IfExists: true},
		AlterClearStatistics{Columns: []string{"id"}, InPartition: "202601", IfExists: true},
		AlterModifyTTL{TTL: []ckom.AnyExpr{ts}},
		AlterRemoveTTL{},
		AlterMaterializeTTL{InPartition: "202601"},
		AlterModifyOrderBy{Exprs: []ckom.AnyExpr{id}},
		AlterModifySampleBy{Expr: id},
		AlterRemoveSampleBy{},
		AlterModifySetting{Settings: []ckom.Setting{ckom.SettingKV("max_bytes_to_merge_at_max_space_in_pool", 1024)}},
		AlterResetSetting{Keys: []string{"max_bytes_to_merge_at_max_space_in_pool"}},
		AlterModifyComment{Comment: "table note"},
		AlterDeleteWhere{Where: ckom.EqExpr(id, ckom.Literal(ckom.UInt64(), 0)), InPartition: "202601"},
		AlterUpdateWhere{Assignments: []ColumnAssignment{AssignColumn("extra", ckom.Literal(ckom.String(), "z"))}, Where: ckom.EqExpr(id, ckom.Literal(ckom.UInt64(), 1)), InPartition: "202601"},
		AlterDropPartition{Partition: "202601"},
		AlterDetachPartition{Partition: "202601", Part: true},
		AlterAttachPartition{Partition: "202601"},
		AlterReplacePartition{Partition: "202601", From: ckom.TableRef{Database: "db", Name: "staging"}},
		AlterMovePartition{Partition: "202601", ToVolume: "cold"},
		AlterFetchPartition{Partition: "202601", FromPath: "/zk/path"},
		AlterFreeze{Partition: "202601", WithName: "bk1"},
		AlterUnfreeze{Partition: "202601", WithName: "bk1"},
		AlterApplyDeletedMask{InPartition: "202601"},
		AlterApplyPatches{InPartition: "202601"},
	}

	aq, err := CompileAlterTable(ref, actions, AlterTableOptions{OnCluster: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ALTER TABLE `db`.`events` ON CLUSTER `c1`",
		"ADD COLUMN IF NOT EXISTS `extra` String DEFAULT 'ok' AFTER `id`",
		"MODIFY COLUMN `extra` REMOVE COMMENT",
		"ADD CONSTRAINT IF NOT EXISTS `c1` CHECK (`id` > 0)",
		"ADD STATISTICS IF NOT EXISTS `id` TYPE tdigest",
		"MODIFY ORDER BY `id`",
		"DELETE IN PARTITION '202601' WHERE (`id` = 0)",
		"UPDATE `extra` = 'z' IN PARTITION '202601' WHERE (`id` = 1)",
		"MOVE PARTITION '202601' TO VOLUME 'cold'",
		"APPLY DELETED MASK IN PARTITION '202601'",
		"APPLY PATCHES IN PARTITION '202601'",
	} {
		if !strings.Contains(aq.Statement, want) {
			t.Fatalf("missing %q in %s", want, aq.Statement)
		}
	}

	// DML Delete & Update allow bound parameters!
	dq, err := CompileDeleteFrom(ref, ckom.Eq(id, uint64(42)), DeleteOptions{
		OnCluster: "c1",
		Settings:  []ckom.Setting{ckom.SettingKV("mutations_sync", 1)},
	})
	if err != nil || dq.Statement != "DELETE FROM `db`.`events` ON CLUSTER `c1` WHERE (`id` = {orm_param1:UInt64}) SETTINGS mutations_sync = 1" || dq.Params["orm_param1"] != uint64(42) {
		t.Fatalf("unexpected DELETE: %+v, %v", dq, err)
	}

	uq, err := CompileUpdate(ref, []ColumnAssignment{AssignColumn("extra", ckom.Param(ckom.String(), "updated"))}, ckom.Eq(id, uint64(7)), UpdateOptions{
		OnCluster: "c1",
		Settings:  []ckom.Setting{ckom.SettingKV("mutations_sync", 1)},
	})
	if err != nil || uq.Statement != "UPDATE `db`.`events` ON CLUSTER `c1` SET `extra` = {orm_param1:String} WHERE (`id` = {orm_param2:UInt64}) SETTINGS mutations_sync = 1" ||
		uq.Params["orm_param1"] != "updated" || uq.Params["orm_param2"] != uint64(7) {
		t.Fatalf("unexpected UPDATE: %+v, %v", uq, err)
	}

	// Omitted WHERE must fail
	if _, err := CompileDeleteFrom(ref, ckom.EqOpt(id, nil)); err == nil {
		t.Fatal("expected omitted WHERE error")
	}
	if _, err := CompileUpdate(ref, []ColumnAssignment{AssignColumn("extra", ckom.Literal(ckom.String(), "x"))}, ckom.EqOpt(id, nil)); err == nil {
		t.Fatal("expected omitted WHERE error")
	}
	if _, err := CompileAlterTable(ref, []AlterTableAction{AlterDeleteWhere{Where: ckom.EqOpt(id, nil)}}); err == nil {
		t.Fatal("expected omitted WHERE error in ALTER DELETE")
	}
}

func TestDDLStatementsAdminIntrospectionRBACTxBackup(t *testing.T) {
	ref := ckom.TableRef{Database: "db", Name: "t"}
	ref2 := ckom.TableRef{Database: "db", Name: "t2"}

	cases := []struct {
		name string
		fn   func() (ckom.CompiledDDL, error)
		want string
	}{
		{"TruncateTable", func() (ckom.CompiledDDL, error) { return CompileTruncateTable(ref, ckom.DropOptions{IfExists: true, Sync: true}) }, "TRUNCATE TABLE IF EXISTS `db`.`t` SYNC"},
		{"TruncateDB", func() (ckom.CompiledDDL, error) { return CompileTruncateDatabase("db", ckom.DropOptions{IfExists: true}) }, "TRUNCATE DATABASE IF EXISTS `db`"},
		{"RenameTable", func() (ckom.CompiledDDL, error) { return CompileRenameTable([]RenamePair{{From: ref, To: ref2}}) }, "RENAME TABLE `db`.`t` TO `db`.`t2`"},
		{"RenameDict", func() (ckom.CompiledDDL, error) { return CompileRenameDictionary([]RenamePair{{From: ref, To: ref2}}) }, "RENAME DICTIONARY `db`.`t` TO `db`.`t2`"},
		{"RenameDB", func() (ckom.CompiledDDL, error) { return CompileRenameDatabase("db1", "db2") }, "RENAME DATABASE `db1` TO `db2`"},
		{"ExchangeTables", func() (ckom.CompiledDDL, error) { return CompileExchangeTables(ref, ref2) }, "EXCHANGE TABLES `db`.`t` AND `db`.`t2`"},
		{"ExchangeDicts", func() (ckom.CompiledDDL, error) { return CompileExchangeDictionaries(ref, ref2) }, "EXCHANGE DICTIONARIES `db`.`t` AND `db`.`t2`"},
		{"Optimize", func() (ckom.CompiledDDL, error) {
			return CompileOptimizeTable(ref, OptimizeOptions{Partition: "202601", Final: true, DeduplicateBy: []string{"id"}})
		}, "OPTIMIZE TABLE `db`.`t` PARTITION '202601' FINAL DEDUPLICATE BY `id`"},
		{"CheckTable", func() (ckom.CompiledDDL, error) { return CompileCheckTable(ref, CheckTableOptions{Partition: "p1"}) }, "CHECK TABLE `db`.`t` PARTITION 'p1'"},
		{"CheckAll", func() (ckom.CompiledDDL, error) { return CompileCheckAllTables() }, "CHECK ALL TABLES"},
		{"CheckDB", func() (ckom.CompiledDDL, error) { return CompileCheckDatabase("db") }, "CHECK DATABASE `db`"},
		{"Attach", func() (ckom.CompiledDDL, error) { return CompileAttachTable(ref, AttachOptions{IfNotExists: true}) }, "ATTACH TABLE IF NOT EXISTS `db`.`t`"},
		{"Detach", func() (ckom.CompiledDDL, error) { return CompileDetachTable(ref, DetachOptions{IfExists: true, Permanently: true, Sync: true}) }, "DETACH TABLE IF EXISTS `db`.`t` PERMANENTLY SYNC"},
		{"Undrop", func() (ckom.CompiledDDL, error) { return CompileUndropTable(ref, UndropOptions{UUID: "u1"}) }, "UNDROP TABLE `db`.`t` UUID 'u1'"},
		{"Exists", func() (ckom.CompiledDDL, error) { return CompileExists(ObjectTable, ref) }, "EXISTS TABLE `db`.`t`"},
		{"Show", func() (ckom.CompiledDDL, error) { return CompileShow(ShowTables, ShowOptions{From: "db", Like: "t%"}) }, "SHOW TABLES FROM `db` LIKE 't%'"},
		{"Describe", func() (ckom.CompiledDDL, error) { return CompileDescribe(DescribeOptions{Target: &ref}) }, "DESCRIBE TABLE `db`.`t`"},
		{"Explain", func() (ckom.CompiledDDL, error) { return CompileExplain(ExplainOptions{Kind: ExplainSyntax, Select: ckom.Select(ckom.Literal(ckom.Int64(), 1))}) }, "EXPLAIN SYNTAX SELECT 1"},
		{"System", func() (ckom.CompiledDDL, error) { return CompileSystem("FLUSH LOGS") }, "SYSTEM FLUSH LOGS"},
		{"Kill", func() (ckom.CompiledDDL, error) { return CompileKill(KillQuery, ckom.EqExpr(ckom.Column("query_id", ckom.String()), ckom.Literal(ckom.String(), "q1")), KillOptions{Mode: KillSync}) }, "KILL QUERY WHERE (`query_id` = 'q1') SYNC"},
		{"Set", func() (ckom.CompiledDDL, error) { return CompileSet(ckom.SettingKV("max_threads", 4)) }, "SET max_threads = 4"},
		{"SetRole", func() (ckom.CompiledDDL, error) { return CompileSetRole(SetRoleOptions{Mode: SetRoleAll}) }, "SET ROLE ALL"},
		{"SetDefaultRole", func() (ckom.CompiledDDL, error) { return CompileSetDefaultRole(SetDefaultRoleOptions{Mode: SetRoleNone, CurrentUser: true}) }, "SET DEFAULT ROLE NONE TO CURRENT_USER"},
		{"Use", func() (ckom.CompiledDDL, error) { return CompileUse("analytics") }, "USE `analytics`"},
		{"CreateRole", func() (ckom.CompiledDDL, error) { return CompileCreateRole([]string{"analyst"}, CreateRoleOptions{IfNotExists: true}) }, "CREATE ROLE IF NOT EXISTS `analyst`"},
		{"DropRole", func() (ckom.CompiledDDL, error) { return CompileDropRole([]string{"analyst"}, DropRBACOptions{IfExists: true}) }, "DROP ROLE IF EXISTS `analyst`"},
		{"CreateUser", func() (ckom.CompiledDDL, error) { return CompileCreateUser("alice", CreateUserOptions{IdentifiedBy: "secret", DefaultRoleAll: true}) }, "CREATE USER `alice` IDENTIFIED BY 'secret' DEFAULT ROLE ALL"},
		{"AlterUser", func() (ckom.CompiledDDL, error) { return CompileAlterUser("alice", AlterUserOptions{RenameTo: "alice2", DefaultRoleNone: true}) }, "ALTER USER `alice` RENAME TO `alice2` DEFAULT ROLE NONE"},
		{"DropUser", func() (ckom.CompiledDDL, error) { return CompileDropUser([]string{"alice2"}, DropRBACOptions{IfExists: true}) }, "DROP USER IF EXISTS `alice2`"},
		{"CreateQuota", func() (ckom.CompiledDDL, error) {
			return CompileCreateQuota("q1", CreateQuotaOptions{
				Intervals: []QuotaInterval{{Interval: cktype.MustNewInterval(1, cktype.Hour), MaxQueries: 100}},
				ToRoles:   []string{"analyst"},
			})
		}, "CREATE QUOTA `q1` FOR INTERVAL 1 HOUR MAX QUERIES = 100 TO `analyst`"},
		{"DropQuota", func() (ckom.CompiledDDL, error) { return CompileDropQuota([]string{"q1"}, DropRBACOptions{IfExists: true}) }, "DROP QUOTA IF EXISTS `q1`"},
		{"CreateRowPolicy", func() (ckom.CompiledDDL, error) {
			return CompileCreateRowPolicy("rp1", ref, CreateRowPolicyOptions{Restrictive: true, Using: ckom.GtExpr(ckom.Column("id", ckom.UInt64()), ckom.Literal(ckom.UInt64(), 0)), ToAll: true})
		}, "CREATE ROW POLICY `rp1` ON `db`.`t` FOR SELECT USING (`id` > 0) AS RESTRICTIVE TO ALL"},
		{"DropRowPolicy", func() (ckom.CompiledDDL, error) { return CompileDropRowPolicy("rp1", ref, DropRBACOptions{IfExists: true}) }, "DROP ROW POLICY IF EXISTS `rp1` ON `db`.`t`"},
		{"CreateProfile", func() (ckom.CompiledDDL, error) {
			return CompileCreateSettingsProfile("sp1", CreateSettingsProfileOptions{Settings: []ckom.Setting{ckom.SettingKV("max_threads", 2)}, ToAllExcept: []string{"default"}})
		}, "CREATE SETTINGS PROFILE `sp1` SETTINGS max_threads = 2 TO ALL EXCEPT `default`"},
		{"DropProfile", func() (ckom.CompiledDDL, error) { return CompileDropSettingsProfile([]string{"sp1"}, DropRBACOptions{IfExists: true}) }, "DROP SETTINGS PROFILE IF EXISTS `sp1`"},
		{"Grant", func() (ckom.CompiledDDL, error) {
			return CompileGrant(GrantRevokeOptions{Privileges: []string{"SELECT"}, On: &ref, Grantees: []string{"analyst"}, WithGrantOption: true})
		}, "GRANT SELECT ON `db`.`t` TO `analyst` WITH GRANT OPTION"},
		{"Revoke", func() (ckom.CompiledDDL, error) {
			return CompileRevoke(GrantRevokeOptions{Roles: []string{"analyst"}, Grantees: []string{"alice"}})
		}, "REVOKE `analyst` FROM `alice`"},
		{"BeginTx", func() (ckom.CompiledDDL, error) { return CompileBeginTransaction() }, "BEGIN TRANSACTION"},
		{"CommitTx", func() (ckom.CompiledDDL, error) { return CompileCommit() }, "COMMIT"},
		{"RollbackTx", func() (ckom.CompiledDDL, error) { return CompileRollback() }, "ROLLBACK"},
		{"SetSnapshot", func() (ckom.CompiledDDL, error) { return CompileSetTransactionSnapshot(42) }, "SET TRANSACTION SNAPSHOT 42"},
		{"Backup", func() (ckom.CompiledDDL, error) {
			return CompileBackup(BackupRestoreOptions{
				Entities:    []BackupEntity{{Kind: BackupTable, Table: ref}},
				Destination: ckom.FuncExpr[any]("Disk", ckom.Literal(ckom.String(), "backups"), ckom.Literal(ckom.String(), "b1.zip")),
				Async:       true,
			})
		}, "BACKUP TABLE `db`.`t` TO Disk('backups', 'b1.zip') ASYNC"},
		{"Restore", func() (ckom.CompiledDDL, error) {
			return CompileRestore(BackupRestoreOptions{
				Entities:    []BackupEntity{{Kind: BackupDatabase, Database: "db"}},
				Destination: ckom.FuncExpr[any]("Disk", ckom.Literal(ckom.String(), "backups"), ckom.Literal(ckom.String(), "b1.zip")),
			})
		}, "RESTORE DATABASE `db` FROM Disk('backups', 'b1.zip')"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := tc.fn()
			if err != nil || !strings.Contains(q.Statement, tc.want) {
				t.Fatalf("got %q (err=%v), want substring %q", q.Statement, err, tc.want)
			}
		})
	}
}

func TestMutationsRejectDroppedPredicates(t *testing.T) {
	tb := ckom.NewTableBuilder("orders", ckom.NewMergeTree())
	tenant := ckom.AddColumn(tb, ckom.Column("tenant_id", ckom.UInt32()))
	id := ckom.AddColumn(tb, ckom.Column("id", ckom.UInt64()))
	status := ckom.AddColumn(tb, ckom.Column("status", ckom.String()))
	table := tb.Build(ckom.TableOptions{OrderBy: []ckom.AnyExpr{id}})
	ref := table.Ref()
	set := []ColumnAssignment{AssignColumn("status", ckom.Literal(ckom.String(), "void"))}

	mutations := []struct {
		name    string
		binds   bool // ALTER and KILL are persisted DDL, which takes no bound parameters.
		compile func(ckom.BoolExpr) error
	}{
		{"DELETE", true, func(where ckom.BoolExpr) error { _, err := CompileDeleteFrom(ref, where); return err }},
		{"UPDATE", true, func(where ckom.BoolExpr) error { _, err := CompileUpdate(ref, set, where); return err }},
		{"ALTER DELETE", false, func(where ckom.BoolExpr) error {
			_, err := CompileAlterTable(ref, []AlterTableAction{AlterDeleteWhere{Where: where}})
			return err
		}},
		{"ALTER UPDATE", false, func(where ckom.BoolExpr) error {
			_, err := CompileAlterTable(ref, []AlterTableAction{AlterUpdateWhere{Assignments: set, Where: where}})
			return err
		}},
		{"KILL", false, func(where ckom.BoolExpr) error { _, err := CompileKill(KillMutation, where); return err }},
	}

	// The caller's optional inputs are empty, so each *Opt helper omits its predicate.
	var ids []uint64
	var noStatus *string
	byTenant := ckom.EqExpr(tenant, ckom.Literal(ckom.UInt32(), 7))
	open := ckom.EqExpr(status, ckom.Literal(ckom.String(), "open"))
	dropped := map[string]ckom.BoolExpr{
		"omitted":             ckom.InOpt(id, ids),
		"And with InOpt":      ckom.And(byTenant, ckom.InOpt(id, ids)),
		"And with EqOpt":      ckom.And(byTenant, ckom.EqOpt(status, noStatus)),
		"Or":                  ckom.Or(byTenant, ckom.NotInOpt(id, ids)),
		"under Not":           ckom.Not(ckom.And(byTenant, ckom.InOpt(id, ids))),
		"under nested groups": ckom.And(byTenant, ckom.Or(open, ckom.GlobalInOpt(id, ids))),
		"under a comparison":  ckom.EqExpr(ckom.And(byTenant, ckom.InOpt(id, ids)), ckom.Literal(ckom.Bool(), true)),
	}
	for _, m := range mutations {
		for name, where := range dropped {
			if err := m.compile(where); err == nil || !strings.Contains(err.Error(), "omitted") {
				t.Errorf("%s with %s: expected an omitted-predicate error, got %v", m.name, name, err)
			}
		}
		if err := m.compile(ckom.And(byTenant, ckom.Not(open))); err != nil {
			t.Errorf("%s with a complete predicate: %v", m.name, err)
		}
		if !m.binds {
			continue
		}
		if err := m.compile(ckom.And(byTenant, ckom.InOpt(id, []uint64{1, 2}), ckom.EqOpt(status, new("open")))); err != nil {
			t.Errorf("%s with every optional value present: %v", m.name, err)
		}
	}

	// A SELECT keeps skipping omitted filters.
	sql, err := ckom.From(table).Where(ckom.And(byTenant, ckom.InOpt(id, ids))).Select(id).ToSQL()
	if err != nil || !strings.Contains(sql.Statement, "`tenant_id` = 7") || strings.Contains(sql.Statement, " IN ") {
		t.Fatalf("unexpected SELECT with an omitted filter: %q, %v", sql.Statement, err)
	}
}

func TestRejectedStatementReturnsValidationError(t *testing.T) {
	_, err := CompileKill(KillQuery, ckom.InOpt[string](ckom.Column("query_id", ckom.String()), nil))
	e, ok := ckom.AsClickHouseError(err)
	if !ok || e.Kind != ckom.ErrorKindClientValidation || e.ExecutionState != ckom.ExecutionStateNotSent ||
		e.Operation != "kill" || e.Cause == nil || !strings.Contains(e.Error(), "omitted") {
		t.Fatalf("unexpected error contract: %#v", err)
	}
}
