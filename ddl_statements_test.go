package ckom

import (
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/cktype"
)

func TestDDLStatementsDatabasesViewsDictsFuncs(t *testing.T) {
	// Databases
	q, err := CompileCreateDatabase("analytics", DatabaseOptions{
		IfNotExists: true,
		OnCluster:   "c1",
		Engine:      NewCustomEngine("Atomic"),
		Comment:     "main db",
	})
	if err != nil || q.Statement != "CREATE DATABASE IF NOT EXISTS `analytics` ON CLUSTER `c1` ENGINE = Atomic COMMENT 'main db'" {
		t.Fatalf("unexpected CREATE DATABASE: %q, %v", q.Statement, err)
	}
	q, err = CompileAlterDatabase("analytics", AlterDatabaseOptions{
		OnCluster: "c1",
		Settings:  []Setting{SettingKV("default_table_engine", "MergeTree")},
	})
	if err != nil || !strings.Contains(q.Statement, "ALTER DATABASE `analytics` ON CLUSTER `c1` MODIFY SETTING default_table_engine = 'MergeTree'") {
		t.Fatalf("unexpected ALTER DATABASE: %q, %v", q.Statement, err)
	}
	q, err = CompileDropDatabase("analytics", DropOptions{IfExists: true, Sync: true, OnCluster: "c1"})
	if err != nil || q.Statement != "DROP DATABASE IF EXISTS `analytics` ON CLUSTER `c1` SYNC" {
		t.Fatalf("unexpected DROP DATABASE: %q, %v", q.Statement, err)
	}

	// Views
	q, err = CompileCreateViewIn("analytics", "v1", ViewOptions{
		OrReplace: true,
		Select:    Select(Literal(Int64(), 1)),
		Comment:   "my view",
	})
	if err != nil || !strings.Contains(q.Statement, "CREATE OR REPLACE VIEW `analytics`.`v1`\nAS SELECT 1\nCOMMENT 'my view'") {
		t.Fatalf("unexpected CREATE VIEW: %q, %v", q.Statement, err)
	}
	q, err = CompileRefreshView(TableRef{Database: "analytics", Name: "v1"})
	if err != nil || q.Statement != "SYSTEM REFRESH VIEW `analytics`.`v1`" {
		t.Fatalf("unexpected REFRESH VIEW: %q, %v", q.Statement, err)
	}
	q, err = CompileDropView(TableRef{Database: "analytics", Name: "v1"}, DropOptions{IfExists: true, Sync: true})
	if err != nil || q.Statement != "DROP VIEW IF EXISTS `analytics`.`v1` SYNC" {
		t.Fatalf("unexpected DROP VIEW: %q, %v", q.Statement, err)
	}

	// Dictionaries
	q, err = CompileCreateDictionaryIn("analytics", "dict1", DictionaryOptions{
		OrReplace: true,
		Attributes: []DictionaryAttribute{
			{Name: "id", Type: UInt64(), Hierarchical: true},
			{Name: "name", Type: String(), Default: "n/a", HasDefault: true, Injective: true},
		},
		PrimaryKey:  []string{"id"},
		SourceName:  "CLICKHOUSE",
		SourceArgs:  []Setting{SettingKV("table", "src"), SettingKV("db", "analytics")},
		LifetimeMin: 10,
		LifetimeMax: 60,
		LayoutName:  "FLAT",
		Settings:    []Setting{SettingKV("dictionary_use_async_executor", 1)},
		Comment:     "lookup",
	})
	if err != nil || !strings.Contains(q.Statement, "CREATE OR REPLACE DICTIONARY `analytics`.`dict1`") ||
		!strings.Contains(q.Statement, "SOURCE(CLICKHOUSE(") || !strings.Contains(q.Statement, "LAYOUT(FLAT())") {
		t.Fatalf("unexpected CREATE DICTIONARY: %q, %v", q.Statement, err)
	}
	q, err = CompileDropDictionary(TableRef{Database: "analytics", Name: "dict1"}, DropOptions{IfExists: true})
	if err != nil || q.Statement != "DROP DICTIONARY IF EXISTS `analytics`.`dict1`" {
		t.Fatalf("unexpected DROP DICTIONARY: %q, %v", q.Statement, err)
	}

	// Functions
	q, err = CompileCreateFunction("add_one", []string{"x"}, FuncExpr[int64]("plus", Column("x", Int64()), Literal(Int64(), 1)), FunctionOptions{OrReplace: true})
	if err != nil || q.Statement != "CREATE OR REPLACE FUNCTION `add_one` AS (x) -> plus(`x`, 1)" {
		t.Fatalf("unexpected CREATE FUNCTION: %q, %v", q.Statement, err)
	}
	q, err = CompileDropFunction("add_one", DropOptions{IfExists: true})
	if err != nil || q.Statement != "DROP FUNCTION IF EXISTS `add_one`" {
		t.Fatalf("unexpected DROP FUNCTION: %q, %v", q.Statement, err)
	}
}

func TestDDLStatementsAlterTableAndDML(t *testing.T) {
	ref := TableRef{Database: "db", Name: "events"}
	id := Column("id", UInt64())
	ts := Column("ts", DateTime())
	extra := Column("extra", String()).Default("ok")

	actions := []AlterTableAction{
		AlterAddColumn{Column: extra, IfNotExists: true, After: "id"},
		AlterDropColumn{Name: "old_col", IfExists: true},
		AlterModifyColumn{Column: Column("extra", String()).Default("v2"), IfExists: true},
		AlterModifyColumn{ColumnName: "extra", Remove: "COMMENT"},
		AlterRenameColumn{From: "a", To: "b", IfExists: true},
		AlterClearColumn{Name: "b", InPartition: "202601", IfExists: true},
		AlterCommentColumn{Name: "b", Comment: "note", IfExists: true},
		AlterAddIndex{Index: Index("ix", id, "minmax", 1), IfNotExists: true, First: true},
		AlterDropIndex{Name: "ix", IfExists: true},
		AlterMaterializeIndex{Name: "ix", InPartition: "202601", IfExists: true},
		AlterClearIndex{Name: "ix", InPartition: "202601", IfExists: true},
		AlterAddProjection{Projection: ProjectionDef{Name: "p", Select: Select(RawExpr[uint64](IdentifierFragment("id")))}, IfNotExists: true},
		AlterDropProjection{Name: "p", IfExists: true},
		AlterMaterializeProjection{Name: "p", InPartition: "202601", IfExists: true},
		AlterClearProjection{Name: "p", InPartition: "202601", IfExists: true},
		AlterAddConstraint{Constraint: CheckConstraint("c1", GtExpr(id, Literal(UInt64(), 0))), IfNotExists: true},
		AlterDropConstraint{Name: "c1", IfExists: true},
		AlterAddStatistics{Columns: []string{"id"}, Types: []string{"tdigest"}, IfNotExists: true},
		AlterModifyStatistics{Columns: []string{"id"}, Types: []string{"uniq"}},
		AlterDropStatistics{Columns: []string{"id"}, IfExists: true},
		AlterMaterializeStatistics{Columns: []string{"id"}, InPartition: "202601", IfExists: true},
		AlterClearStatistics{Columns: []string{"id"}, InPartition: "202601", IfExists: true},
		AlterModifyTTL{TTL: []AnyExpr{ts}},
		AlterRemoveTTL{},
		AlterMaterializeTTL{InPartition: "202601"},
		AlterModifyOrderBy{Exprs: []AnyExpr{id}},
		AlterModifySampleBy{Expr: id},
		AlterRemoveSampleBy{},
		AlterModifySetting{Settings: []Setting{SettingKV("max_bytes_to_merge_at_max_space_in_pool", 1024)}},
		AlterResetSetting{Keys: []string{"max_bytes_to_merge_at_max_space_in_pool"}},
		AlterModifyComment{Comment: "table note"},
		AlterDeleteWhere{Where: EqExpr(id, Literal(UInt64(), 0)), InPartition: "202601"},
		AlterUpdateWhere{Assignments: []ColumnAssignment{AssignColumn("extra", Literal(String(), "z"))}, Where: EqExpr(id, Literal(UInt64(), 1)), InPartition: "202601"},
		AlterDropPartition{Partition: "202601"},
		AlterDetachPartition{Partition: "202601", Part: true},
		AlterAttachPartition{Partition: "202601"},
		AlterReplacePartition{Partition: "202601", From: TableRef{Database: "db", Name: "staging"}},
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
	dq, err := CompileDeleteFrom(ref, Eq(id, uint64(42)), DeleteOptions{
		OnCluster: "c1",
		Settings:  []Setting{SettingKV("mutations_sync", 1)},
	})
	if err != nil || dq.Statement != "DELETE FROM `db`.`events` ON CLUSTER `c1` WHERE (`id` = {orm_param1:UInt64}) SETTINGS mutations_sync = 1" || dq.Params["orm_param1"] != uint64(42) {
		t.Fatalf("unexpected DELETE: %+v, %v", dq, err)
	}

	uq, err := CompileUpdate(ref, []ColumnAssignment{AssignColumn("extra", Param(String(), "updated"))}, Eq(id, uint64(7)), UpdateOptions{
		OnCluster: "c1",
		Settings:  []Setting{SettingKV("mutations_sync", 1)},
	})
	if err != nil || uq.Statement != "UPDATE `db`.`events` ON CLUSTER `c1` SET `extra` = {orm_param1:String} WHERE (`id` = {orm_param2:UInt64}) SETTINGS mutations_sync = 1" ||
		uq.Params["orm_param1"] != "updated" || uq.Params["orm_param2"] != uint64(7) {
		t.Fatalf("unexpected UPDATE: %+v, %v", uq, err)
	}

	// Omitted WHERE must fail
	if _, err := CompileDeleteFrom(ref, EqOpt(id, nil)); err == nil {
		t.Fatal("expected omitted WHERE error")
	}
	if _, err := CompileUpdate(ref, []ColumnAssignment{AssignColumn("extra", Literal(String(), "x"))}, EqOpt(id, nil)); err == nil {
		t.Fatal("expected omitted WHERE error")
	}
	if _, err := CompileAlterTable(ref, []AlterTableAction{AlterDeleteWhere{Where: EqOpt(id, nil)}}); err == nil {
		t.Fatal("expected omitted WHERE error in ALTER DELETE")
	}
}

func TestDDLStatementsAdminIntrospectionRBACTxBackup(t *testing.T) {
	ref := TableRef{Database: "db", Name: "t"}
	ref2 := TableRef{Database: "db", Name: "t2"}

	cases := []struct {
		name string
		fn   func() (CompiledDDL, error)
		want string
	}{
		{"TruncateTable", func() (CompiledDDL, error) { return CompileTruncateTable(ref, DropOptions{IfExists: true, Sync: true}) }, "TRUNCATE TABLE IF EXISTS `db`.`t` SYNC"},
		{"TruncateDB", func() (CompiledDDL, error) { return CompileTruncateDatabase("db", DropOptions{IfExists: true}) }, "TRUNCATE DATABASE IF EXISTS `db`"},
		{"RenameTable", func() (CompiledDDL, error) { return CompileRenameTable([]RenamePair{{From: ref, To: ref2}}) }, "RENAME TABLE `db`.`t` TO `db`.`t2`"},
		{"RenameDict", func() (CompiledDDL, error) { return CompileRenameDictionary([]RenamePair{{From: ref, To: ref2}}) }, "RENAME DICTIONARY `db`.`t` TO `db`.`t2`"},
		{"RenameDB", func() (CompiledDDL, error) { return CompileRenameDatabase("db1", "db2") }, "RENAME DATABASE `db1` TO `db2`"},
		{"ExchangeTables", func() (CompiledDDL, error) { return CompileExchangeTables(ref, ref2) }, "EXCHANGE TABLES `db`.`t` AND `db`.`t2`"},
		{"ExchangeDicts", func() (CompiledDDL, error) { return CompileExchangeDictionaries(ref, ref2) }, "EXCHANGE DICTIONARIES `db`.`t` AND `db`.`t2`"},
		{"Optimize", func() (CompiledDDL, error) {
			return CompileOptimizeTable(ref, OptimizeOptions{Partition: "202601", Final: true, DeduplicateBy: []string{"id"}})
		}, "OPTIMIZE TABLE `db`.`t` PARTITION '202601' FINAL DEDUPLICATE BY `id`"},
		{"CheckTable", func() (CompiledDDL, error) { return CompileCheckTable(ref, CheckTableOptions{Partition: "p1"}) }, "CHECK TABLE `db`.`t` PARTITION 'p1'"},
		{"CheckAll", func() (CompiledDDL, error) { return CompileCheckAllTables() }, "CHECK ALL TABLES"},
		{"CheckDB", func() (CompiledDDL, error) { return CompileCheckDatabase("db") }, "CHECK DATABASE `db`"},
		{"Attach", func() (CompiledDDL, error) { return CompileAttachTable(ref, AttachOptions{IfNotExists: true}) }, "ATTACH TABLE IF NOT EXISTS `db`.`t`"},
		{"Detach", func() (CompiledDDL, error) { return CompileDetachTable(ref, DetachOptions{IfExists: true, Permanently: true, Sync: true}) }, "DETACH TABLE IF EXISTS `db`.`t` PERMANENTLY SYNC"},
		{"Undrop", func() (CompiledDDL, error) { return CompileUndropTable(ref, UndropOptions{UUID: "u1"}) }, "UNDROP TABLE `db`.`t` UUID 'u1'"},
		{"Exists", func() (CompiledDDL, error) { return CompileExists(ObjectTable, ref) }, "EXISTS TABLE `db`.`t`"},
		{"Show", func() (CompiledDDL, error) { return CompileShow(ShowTables, ShowOptions{From: "db", Like: "t%"}) }, "SHOW TABLES FROM `db` LIKE 't%'"},
		{"Describe", func() (CompiledDDL, error) { return CompileDescribe(DescribeOptions{Target: &ref}) }, "DESCRIBE TABLE `db`.`t`"},
		{"Explain", func() (CompiledDDL, error) { return CompileExplain(ExplainOptions{Kind: ExplainSyntax, Select: Select(Literal(Int64(), 1))}) }, "EXPLAIN SYNTAX SELECT 1"},
		{"System", func() (CompiledDDL, error) { return CompileSystem("FLUSH LOGS") }, "SYSTEM FLUSH LOGS"},
		{"Kill", func() (CompiledDDL, error) { return CompileKill(KillQuery, EqExpr(Column("query_id", String()), Literal(String(), "q1")), KillOptions{Mode: KillSync}) }, "KILL QUERY WHERE (`query_id` = 'q1') SYNC"},
		{"Set", func() (CompiledDDL, error) { return CompileSet(SettingKV("max_threads", 4)) }, "SET max_threads = 4"},
		{"SetRole", func() (CompiledDDL, error) { return CompileSetRole(SetRoleOptions{Mode: SetRoleAll}) }, "SET ROLE ALL"},
		{"SetDefaultRole", func() (CompiledDDL, error) { return CompileSetDefaultRole(SetDefaultRoleOptions{Mode: SetRoleNone, CurrentUser: true}) }, "SET DEFAULT ROLE NONE TO CURRENT_USER"},
		{"Use", func() (CompiledDDL, error) { return CompileUse("analytics") }, "USE `analytics`"},
		{"CreateRole", func() (CompiledDDL, error) { return CompileCreateRole([]string{"analyst"}, CreateRoleOptions{IfNotExists: true}) }, "CREATE ROLE IF NOT EXISTS `analyst`"},
		{"DropRole", func() (CompiledDDL, error) { return CompileDropRole([]string{"analyst"}, DropRBACOptions{IfExists: true}) }, "DROP ROLE IF EXISTS `analyst`"},
		{"CreateUser", func() (CompiledDDL, error) { return CompileCreateUser("alice", CreateUserOptions{IdentifiedBy: "secret", DefaultRoleAll: true}) }, "CREATE USER `alice` IDENTIFIED BY 'secret' DEFAULT ROLE ALL"},
		{"AlterUser", func() (CompiledDDL, error) { return CompileAlterUser("alice", AlterUserOptions{RenameTo: "alice2", DefaultRoleNone: true}) }, "ALTER USER `alice` RENAME TO `alice2` DEFAULT ROLE NONE"},
		{"DropUser", func() (CompiledDDL, error) { return CompileDropUser([]string{"alice2"}, DropRBACOptions{IfExists: true}) }, "DROP USER IF EXISTS `alice2`"},
		{"CreateQuota", func() (CompiledDDL, error) {
			return CompileCreateQuota("q1", CreateQuotaOptions{
				Intervals: []QuotaInterval{{Interval: cktype.MustNewInterval(1, cktype.Hour), MaxQueries: 100}},
				ToRoles:   []string{"analyst"},
			})
		}, "CREATE QUOTA `q1` FOR INTERVAL 1 HOUR MAX QUERIES = 100 TO `analyst`"},
		{"DropQuota", func() (CompiledDDL, error) { return CompileDropQuota([]string{"q1"}, DropRBACOptions{IfExists: true}) }, "DROP QUOTA IF EXISTS `q1`"},
		{"CreateRowPolicy", func() (CompiledDDL, error) {
			return CompileCreateRowPolicy("rp1", ref, CreateRowPolicyOptions{Restrictive: true, Using: GtExpr(Column("id", UInt64()), Literal(UInt64(), 0)), ToAll: true})
		}, "CREATE ROW POLICY `rp1` ON `db`.`t` FOR SELECT USING (`id` > 0) AS RESTRICTIVE TO ALL"},
		{"DropRowPolicy", func() (CompiledDDL, error) { return CompileDropRowPolicy("rp1", ref, DropRBACOptions{IfExists: true}) }, "DROP ROW POLICY IF EXISTS `rp1` ON `db`.`t`"},
		{"CreateProfile", func() (CompiledDDL, error) {
			return CompileCreateSettingsProfile("sp1", CreateSettingsProfileOptions{Settings: []Setting{SettingKV("max_threads", 2)}, ToAllExcept: []string{"default"}})
		}, "CREATE SETTINGS PROFILE `sp1` SETTINGS max_threads = 2 TO ALL EXCEPT `default`"},
		{"DropProfile", func() (CompiledDDL, error) { return CompileDropSettingsProfile([]string{"sp1"}, DropRBACOptions{IfExists: true}) }, "DROP SETTINGS PROFILE IF EXISTS `sp1`"},
		{"Grant", func() (CompiledDDL, error) {
			return CompileGrant(GrantRevokeOptions{Privileges: []string{"SELECT"}, On: &ref, Grantees: []string{"analyst"}, WithGrantOption: true})
		}, "GRANT SELECT ON `db`.`t` TO `analyst` WITH GRANT OPTION"},
		{"Revoke", func() (CompiledDDL, error) {
			return CompileRevoke(GrantRevokeOptions{Roles: []string{"analyst"}, Grantees: []string{"alice"}})
		}, "REVOKE `analyst` FROM `alice`"},
		{"BeginTx", func() (CompiledDDL, error) { return CompileBeginTransaction() }, "BEGIN TRANSACTION"},
		{"CommitTx", func() (CompiledDDL, error) { return CompileCommit() }, "COMMIT"},
		{"RollbackTx", func() (CompiledDDL, error) { return CompileRollback() }, "ROLLBACK"},
		{"SetSnapshot", func() (CompiledDDL, error) { return CompileSetTransactionSnapshot(42) }, "SET TRANSACTION SNAPSHOT 42"},
		{"Backup", func() (CompiledDDL, error) {
			return CompileBackup(BackupRestoreOptions{
				Entities:    []BackupEntity{{Kind: BackupTable, Table: ref}},
				Destination: FuncExpr[any]("Disk", Literal(String(), "backups"), Literal(String(), "b1.zip")),
				Async:       true,
			})
		}, "BACKUP TABLE `db`.`t` TO Disk('backups', 'b1.zip') ASYNC"},
		{"Restore", func() (CompiledDDL, error) {
			return CompileRestore(BackupRestoreOptions{
				Entities:    []BackupEntity{{Kind: BackupDatabase, Database: "db"}},
				Destination: FuncExpr[any]("Disk", Literal(String(), "backups"), Literal(String(), "b1.zip")),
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
	tb := NewTableBuilder("orders", NewMergeTree())
	tenant := AddColumn(tb, Column("tenant_id", UInt32()))
	id := AddColumn(tb, Column("id", UInt64()))
	status := AddColumn(tb, Column("status", String()))
	table := tb.Build(TableOptions{OrderBy: []AnyExpr{id}})
	ref := table.Ref()
	set := []ColumnAssignment{AssignColumn("status", Literal(String(), "void"))}

	mutations := []struct {
		name    string
		binds   bool // ALTER and KILL are persisted DDL, which takes no bound parameters.
		compile func(BoolExpr) error
	}{
		{"DELETE", true, func(where BoolExpr) error { _, err := CompileDeleteFrom(ref, where); return err }},
		{"UPDATE", true, func(where BoolExpr) error { _, err := CompileUpdate(ref, set, where); return err }},
		{"ALTER DELETE", false, func(where BoolExpr) error {
			_, err := CompileAlterTable(ref, []AlterTableAction{AlterDeleteWhere{Where: where}})
			return err
		}},
		{"ALTER UPDATE", false, func(where BoolExpr) error {
			_, err := CompileAlterTable(ref, []AlterTableAction{AlterUpdateWhere{Assignments: set, Where: where}})
			return err
		}},
		{"KILL", false, func(where BoolExpr) error { _, err := CompileKill(KillMutation, where); return err }},
	}

	// The caller's optional inputs are empty, so each *Opt helper omits its predicate.
	var ids []uint64
	var noStatus *string
	byTenant := EqExpr(tenant, Literal(UInt32(), 7))
	open := EqExpr(status, Literal(String(), "open"))
	dropped := map[string]BoolExpr{
		"omitted":             InOpt(id, ids),
		"And with InOpt":      And(byTenant, InOpt(id, ids)),
		"And with EqOpt":      And(byTenant, EqOpt(status, noStatus)),
		"Or":                  Or(byTenant, NotInOpt(id, ids)),
		"under Not":           Not(And(byTenant, InOpt(id, ids))),
		"under nested groups": And(byTenant, Or(open, GlobalInOpt(id, ids))),
		"under a comparison":  EqExpr(And(byTenant, InOpt(id, ids)), Literal(Bool(), true)),
	}
	for _, m := range mutations {
		for name, where := range dropped {
			if err := m.compile(where); err == nil || !strings.Contains(err.Error(), "omitted") {
				t.Errorf("%s with %s: expected an omitted-predicate error, got %v", m.name, name, err)
			}
		}
		if err := m.compile(And(byTenant, Not(open))); err != nil {
			t.Errorf("%s with a complete predicate: %v", m.name, err)
		}
		if !m.binds {
			continue
		}
		if err := m.compile(And(byTenant, InOpt(id, []uint64{1, 2}), EqOpt(status, new("open")))); err != nil {
			t.Errorf("%s with every optional value present: %v", m.name, err)
		}
	}

	// A SELECT keeps skipping omitted filters.
	sql := compileSQL(t, From(table).Where(And(byTenant, InOpt(id, ids))).Select(id))
	if !strings.Contains(sql.Statement, "`tenant_id` = 7") || strings.Contains(sql.Statement, " IN ") {
		t.Fatalf("unexpected SELECT with an omitted filter: %s", sql.Statement)
	}
}
