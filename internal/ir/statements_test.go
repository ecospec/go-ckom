package ir

import (
	"testing"

	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/internal/chtype"
)

func TestDatabasesViewsDictionariesFunctions(t *testing.T) {
	t.Parallel()
	ddl := NewDDLCompiler(CompilerConfig{})

	q, err := ddl.CompileCreateDatabase(DatabaseDef{
		Name: "analytics", IfNotExists: true, OnCluster: "c1",
		Engine: EngineDef{Kind: EngineCustom, CustomName: "Atomic"}, Comment: "main db",
	})
	if requireQuery(t, q, err).Statement != "CREATE DATABASE IF NOT EXISTS `analytics` ON CLUSTER `c1` ENGINE = Atomic COMMENT 'main db'" || q.Mode != ModeCommand {
		t.Fatal(q)
	}

	q, err = ddl.CompileAlterDatabase(AlterDatabasePlan{Name: "analytics", Settings: []Setting{{Key: "comment", Value: "v2"}}})
	requireSQL(t, requireQuery(t, q, err).Statement, "ALTER DATABASE `analytics` MODIFY SETTING comment = 'v2'")

	q, err = ddl.CompileDropDatabase("analytics", DropOptions{IfExists: true, Sync: true, OnCluster: "c1"})
	if requireQuery(t, q, err).Statement != "DROP DATABASE IF EXISTS `analytics` ON CLUSTER `c1` SYNC" {
		t.Fatal(q)
	}

	q, err = ddl.CompileCreateView(ViewDef{
		Database: "db", Name: "v1", OrReplace: true, Select: selectOf(one), Comment: "view",
	})
	requireSQL(t, requireQuery(t, q, err).Statement, "CREATE OR REPLACE VIEW `db`.`v1`\nAS SELECT 1\nCOMMENT 'view'")

	q, err = ddl.CompileDropView(TableRef{Database: "db", Name: "v1"}, DropOptions{IfExists: true, Sync: true})
	if requireQuery(t, q, err).Statement != "DROP VIEW IF EXISTS `db`.`v1` SYNC" {
		t.Fatal(q)
	}

	q, err = ddl.CompileRefreshView(TableRef{Database: "db", Name: "mv1"})
	if requireQuery(t, q, err).Statement != "SYSTEM REFRESH VIEW `db`.`mv1`" {
		t.Fatal(q)
	}

	q, err = ddl.CompileCreateDictionary(DictionaryDef{
		Database: "db", Name: "users_dict", OrReplace: true,
		Attributes: []DictionaryAttribute{
			{Name: "id", Type: chtype.MustParse("UInt64")},
			{Name: "name", Type: stringType, HasDefault: true, Default: "anon", Expression: FuncCall{Name: "upper", Args: []ExprNode{ColumnRef{Name: "raw"}}}},
			{Name: "parent", Type: chtype.MustParse("UInt64"), Hierarchical: true, Injective: true, IsObjectID: true},
		},
		PrimaryKey:  []string{"id"},
		SourceName:  "clickhouse",
		SourceArgs:  []Setting{{Key: "table", Value: "users"}},
		LifetimeMin: 10, LifetimeMax: 60,
		LayoutName: "flat",
		Settings:   []Setting{{Key: "max_threads", Value: 2}},
		Comment:    "dict",
	})
	requireSQL(t, requireQuery(t, q, err).Statement,
		"CREATE OR REPLACE DICTIONARY `db`.`users_dict`",
		"`id` UInt64", "`name` String DEFAULT 'anon' EXPRESSION upper(`raw`)",
		"`parent` UInt64 HIERARCHICAL INJECTIVE IS_OBJECT_ID",
		"PRIMARY KEY `id`", "SOURCE(CLICKHOUSE(table 'users'))",
		"LIFETIME(MIN 10 MAX 60)", "LAYOUT(FLAT())", "SETTINGS(max_threads = 2)", "COMMENT 'dict'",
	)

	q, err = ddl.CompileDropDictionary(TableRef{Database: "db", Name: "users_dict"}, DropOptions{IfExists: true, Sync: true})
	if requireQuery(t, q, err).Statement != "DROP DICTIONARY IF EXISTS `db`.`users_dict` SYNC" {
		t.Fatal(q)
	}

	q, err = ddl.CompileCreateFunction(FunctionDef{
		Name: "add_one", OrReplace: true, Params: []string{"x"}, Body: Binary{Op: BinaryAdd, Left: ColumnRef{Name: "x"}, Right: one},
	})
	if requireQuery(t, q, err).Statement != "CREATE OR REPLACE FUNCTION `add_one` AS (x) -> (`x` + 1)" {
		t.Fatal(q)
	}

	q, err = ddl.CompileDropFunction("add_one", DropOptions{IfExists: true})
	if requireQuery(t, q, err).Statement != "DROP FUNCTION IF EXISTS `add_one`" {
		t.Fatal(q)
	}

	// Persisted DDL forbids parameters and FORMAT
	_, err = ddl.CompileCreateView(ViewDef{Name: "v", Select: selectOf(Param{Value: 1})})
	requireError(t, err, "forbidden")
	_, err = ddl.CompileCreateView(ViewDef{Name: "v", Select: &SelectPlan{Projections: []Projection{{Expr: one}}, Format: "JSON"}})
	requireError(t, err, "FORMAT")
}

func TestAlterTableAllActions(t *testing.T) {
	t.Parallel()
	ddl := NewDDLCompiler(CompilerConfig{})
	tbl := TableRef{Database: "db", Name: "events"}

	actions := []struct {
		action AlterTableAction
		want   string
	}{
		{AlterAddColumn{Column: ColumnDef{Name: "c", Type: intType}, IfNotExists: true, After: "id"}, "ADD COLUMN IF NOT EXISTS `c` Int64 AFTER `id`"},
		{AlterDropColumn{Name: "c", IfExists: true}, "DROP COLUMN IF EXISTS `c`"},
		{AlterModifyColumn{Column: ColumnDef{Name: "c", Type: stringType}, IfExists: true}, "MODIFY COLUMN IF EXISTS `c` String"},
		{AlterModifyColumn{Column: ColumnDef{Name: "c"}, Remove: "DEFAULT"}, "MODIFY COLUMN `c` REMOVE DEFAULT"},
		{AlterRenameColumn{From: "c", To: "c2", IfExists: true}, "RENAME COLUMN IF EXISTS `c` TO `c2`"},
		{AlterClearColumn{Name: "c2", InPartition: "2025", IfExists: true}, "CLEAR COLUMN IF EXISTS `c2` IN PARTITION '2025'"},
		{AlterCommentColumn{Name: "c2", Comment: "note", IfExists: true}, "COMMENT COLUMN IF EXISTS `c2` 'note'"},
		{AlterAddIndex{Index: IndexDef{Name: "idx", Expr: column, Type: "minmax", Granularity: 4}, IfNotExists: true, First: true}, "ADD INDEX IF NOT EXISTS `idx` `value` TYPE minmax GRANULARITY 4 FIRST"},
		{AlterDropIndex{Name: "idx", IfExists: true}, "DROP INDEX IF EXISTS `idx`"},
		{AlterMaterializeIndex{Name: "idx", InPartition: "2025", IfExists: true}, "MATERIALIZE INDEX IF EXISTS `idx` IN PARTITION '2025'"},
		{AlterClearIndex{Name: "idx", InPartition: "2025", IfExists: true}, "CLEAR INDEX IF EXISTS `idx` IN PARTITION '2025'"},
		{AlterAddProjection{Projection: ProjectionDef{Name: "p1", Select: selectOf(one)}, IfNotExists: true, After: "idx"}, "ADD PROJECTION IF NOT EXISTS `p1` (SELECT 1) AFTER `idx`"},
		{AlterDropProjection{Name: "p1", IfExists: true}, "DROP PROJECTION IF EXISTS `p1`"},
		{AlterMaterializeProjection{Name: "p1", InPartition: "2025", IfExists: true}, "MATERIALIZE PROJECTION IF EXISTS `p1` IN PARTITION '2025'"},
		{AlterClearProjection{Name: "p1", InPartition: "2025", IfExists: true}, "CLEAR PROJECTION IF EXISTS `p1` IN PARTITION '2025'"},
		{AlterAddConstraint{Constraint: ConstraintDef{Name: "chk", Kind: ConstraintCheck, Expr: Binary{Op: BinaryGt, Left: column, Right: one}}, IfNotExists: true}, "ADD CONSTRAINT IF NOT EXISTS `chk` CHECK (`value` > 1)"},
		{AlterDropConstraint{Name: "chk", IfExists: true}, "DROP CONSTRAINT IF EXISTS `chk`"},
		{AlterAddStatistics{Columns: []string{"a", "b"}, Types: []string{"tdigest", "uniq"}, IfNotExists: true}, "ADD STATISTICS IF NOT EXISTS `a`, `b` TYPE tdigest, uniq"},
		{AlterModifyStatistics{Columns: []string{"a"}, Types: []string{"minmax"}}, "MODIFY STATISTICS `a` TYPE minmax"},
		{AlterDropStatistics{Columns: []string{"a"}, IfExists: true}, "DROP STATISTICS IF EXISTS `a`"},
		{AlterMaterializeStatistics{Columns: []string{"a"}, InPartition: "2025", IfExists: true}, "MATERIALIZE STATISTICS IF EXISTS `a` IN PARTITION '2025'"},
		{AlterClearStatistics{Columns: []string{"a"}, InPartition: "2025", IfExists: true}, "CLEAR STATISTICS IF EXISTS `a` IN PARTITION '2025'"},
		{AlterModifyTTL{TTL: []ExprNode{column}}, "MODIFY TTL `value`"},
		{AlterRemoveTTL{}, "REMOVE TTL"},
		{AlterMaterializeTTL{InPartition: "2025"}, "MATERIALIZE TTL IN PARTITION '2025'"},
		{AlterModifyOrderBy{Exprs: []ExprNode{column, one}}, "MODIFY ORDER BY (`value`, 1)"},
		{AlterModifyOrderBy{}, "MODIFY ORDER BY tuple()"},
		{AlterModifySampleBy{Expr: column}, "MODIFY SAMPLE BY `value`"},
		{AlterRemoveSampleBy{}, "REMOVE SAMPLE BY"},
		{AlterModifySetting{Settings: []Setting{{Key: "max_parts_in_total", Value: 100}}}, "MODIFY SETTING max_parts_in_total = 100"},
		{AlterResetSetting{Keys: []string{"max_parts_in_total"}}, "RESET SETTING max_parts_in_total"},
		{AlterModifyComment{Comment: "table comment"}, "MODIFY COMMENT 'table comment'"},
		{AlterDeleteWhere{Where: Binary{Op: BinaryEq, Left: column, Right: one}, InPartition: "2025"}, "DELETE IN PARTITION '2025' WHERE (`value` = 1)"},
		{AlterUpdateWhere{Assignments: []ColumnAssignment{{Column: "value", Expr: two}}, Where: one, InPartition: "2025"}, "UPDATE `value` = 2 IN PARTITION '2025' WHERE 1"},
		{AlterDropPartition{Partition: "2025"}, "DROP PARTITION '2025'"},
		{AlterDetachPartition{Partition: "2025"}, "DETACH PARTITION '2025'"},
		{AlterAttachPartition{Partition: "2025", Part: true}, "ATTACH PART '2025'"},
		{AlterReplacePartition{Partition: "2025", From: TableRef{Name: "src"}}, "REPLACE PARTITION '2025' FROM `src`"},
		{AlterMovePartition{Partition: "2025", ToVolume: "cold"}, "MOVE PARTITION '2025' TO VOLUME 'cold'"},
		{AlterMovePartition{Partition: "2025", ToTable: &TableRef{Name: "archive"}}, "MOVE PARTITION '2025' TO TABLE `archive`"},
		{AlterFetchPartition{Partition: "2025", FromPath: "/zk/p"}, "FETCH PARTITION '2025' FROM '/zk/p'"},
		{AlterFreeze{Partition: "2025", WithName: "snap1"}, "FREEZE PARTITION '2025' WITH NAME 'snap1'"},
		{AlterUnfreeze{Partition: "2025", WithName: "snap1"}, "UNFREEZE PARTITION '2025' WITH NAME 'snap1'"},
		{AlterApplyDeletedMask{InPartition: "2025"}, "APPLY DELETED MASK IN PARTITION '2025'"},
		{AlterApplyPatches{InPartition: "2025"}, "APPLY PATCHES IN PARTITION '2025'"},
	}

	for _, tc := range actions {
		q, err := ddl.CompileAlterTable(AlterTablePlan{Table: tbl, Actions: []AlterTableAction{tc.action}})
		q = requireQuery(t, q, err)
		if q.Mode != ModeCommand {
			t.Fatalf("expected ModeCommand, got %v", q.Mode)
		}
		requireSQL(t, q.Statement, "ALTER TABLE `db`.`events` "+tc.want)
	}

	_, err := ddl.CompileAlterTable(AlterTablePlan{Table: tbl})
	requireError(t, err, "at least one action")
	_, err = ddl.CompileAlterTable(AlterTablePlan{Table: tbl, Actions: []AlterTableAction{AlterDeleteWhere{Where: Param{Value: 1}}}})
	requireError(t, err, "forbidden")
}

func TestDMLAdminIntrospectionOperationalRBACBackup(t *testing.T) {
	t.Parallel()
	ddl := NewDDLCompiler(CompilerConfig{})

	// DML with bound params
	q, err := compiler.CompileDeleteFrom(DeletePlan{
		Table: TableRef{Database: "db", Name: "events"}, OnCluster: "c1",
		Where: Binary{Op: BinaryEq, Left: ColumnRef{Name: "id"}, Right: Param{Value: int64(42)}},
	})
	q = requireQuery(t, q, err)
	if q.Mode != ModeCommand || q.Statement != "DELETE FROM `db`.`events` ON CLUSTER `c1` WHERE (`id` = {orm_param1:Int64})" || q.Params["orm_param1"] != int64(42) {
		t.Fatal(q)
	}

	q, err = ddl.CompileUpdate(UpdatePlan{
		Table:       TableRef{Name: "events"},
		Assignments: []ColumnAssignment{{Column: "name", Expr: Param{Value: "v2"}}},
		Where:       Binary{Op: BinaryEq, Left: ColumnRef{Name: "id"}, Right: Param{Value: int64(7)}},
		Settings:    []Setting{{Key: "mutations_sync", Value: 1}},
	})
	q = requireQuery(t, q, err)
	if q.Mode != ModeCommand || q.Statement != "UPDATE `events` SET `name` = {orm_param1:String} WHERE (`id` = {orm_param2:Int64}) SETTINGS mutations_sync = 1" {
		t.Fatal(q)
	}

	// Table/DB Admin
	for _, tc := range []struct {
		compile func() (CompiledQuery, error)
		mode    QueryMode
		want    string
	}{
		{func() (CompiledQuery, error) {
			return ddl.CompileTruncateTable(TableRef{Database: "db", Name: "t"}, DropOptions{IfExists: true, Sync: true})
		}, ModeCommand, "TRUNCATE TABLE IF EXISTS `db`.`t` SYNC"},
		{func() (CompiledQuery, error) {
			return ddl.CompileTruncateDatabase("db", DropOptions{IfExists: true, Sync: true})
		}, ModeCommand, "TRUNCATE DATABASE IF EXISTS `db` SYNC"},
		{func() (CompiledQuery, error) {
			return ddl.CompileRenameTable(RenamePlan{Pairs: []RenamePair{{From: TableRef{Name: "a"}, To: TableRef{Name: "b"}}}})
		}, ModeCommand, "RENAME TABLE `a` TO `b`"},
		{func() (CompiledQuery, error) { return ddl.CompileRenameDatabase("d1", "d2", "") }, ModeCommand, "RENAME DATABASE `d1` TO `d2`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileRenameDictionary(RenamePlan{Pairs: []RenamePair{{From: TableRef{Name: "d1"}, To: TableRef{Name: "d2"}}}})
		}, ModeCommand, "RENAME DICTIONARY `d1` TO `d2`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileExchangeTables(TableRef{Name: "a"}, TableRef{Name: "b"}, "")
		}, ModeCommand, "EXCHANGE TABLES `a` AND `b`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileExchangeDictionaries(TableRef{Name: "a"}, TableRef{Name: "b"}, "")
		}, ModeCommand, "EXCHANGE DICTIONARIES `a` AND `b`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileOptimizeTable(OptimizePlan{Table: TableRef{Name: "t"}, Partition: "2025", Final: true, DeduplicateBy: []string{"id"}})
		}, ModeCommand, "OPTIMIZE TABLE `t` PARTITION '2025' FINAL DEDUPLICATE BY `id`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileCheckTable(CheckTablePlan{Table: TableRef{Name: "t"}, Partition: "2025"})
		}, ModeQuery, "CHECK TABLE `t` PARTITION '2025'"},
		{func() (CompiledQuery, error) { return ddl.CompileCheckAllTables() }, ModeQuery, "CHECK ALL TABLES"},
		{func() (CompiledQuery, error) { return ddl.CompileCheckDatabase("db") }, ModeQuery, "CHECK DATABASE `db`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileAttachTable(AttachPlan{Table: TableRef{Name: "t"}, IfNotExists: true})
		}, ModeCommand, "ATTACH TABLE IF NOT EXISTS `t`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDetachTable(DetachPlan{Table: TableRef{Name: "t"}, IfExists: true, Permanently: true, Sync: true})
		}, ModeCommand, "DETACH TABLE IF EXISTS `t` PERMANENTLY SYNC"},
		{func() (CompiledQuery, error) {
			return ddl.CompileUndropTable(UndropPlan{Table: TableRef{Name: "t"}, UUID: "abc"})
		}, ModeCommand, "UNDROP TABLE `t` UUID 'abc'"},

		// Introspection
		{func() (CompiledQuery, error) {
			return ddl.CompileExists(ExistsPlan{Kind: ObjectTable, Target: TableRef{Database: "db", Name: "t"}})
		}, ModeQuery, "EXISTS TABLE `db`.`t`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileShow(ShowPlan{Kind: ShowTables, From: "db", Like: "%ev%", Limit: Literal{Value: 10}})
		}, ModeQuery, "SHOW TABLES FROM `db` LIKE '%ev%' LIMIT 10"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDescribe(DescribePlan{Target: &TableRef{Name: "t"}})
		}, ModeQuery, "DESCRIBE TABLE `t`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileExplain(ExplainPlan{Kind: ExplainSyntax, Select: selectOf(one)})
		}, ModeQuery, "EXPLAIN SYNTAX SELECT 1"},

		// Operational & Session
		{func() (CompiledQuery, error) { return ddl.CompileSystem(SystemPlan{Action: "flush logs"}) }, ModeCommand, "SYSTEM FLUSH LOGS"},
		{func() (CompiledQuery, error) {
			return ddl.CompileKill(KillPlan{Target: KillQuery, Where: one, Mode: KillSync})
		}, ModeCommand, "KILL QUERY WHERE 1 SYNC"},
		{func() (CompiledQuery, error) {
			return ddl.CompileSet([]Setting{{Key: "max_threads", Value: 4}})
		}, ModeCommand, "SET max_threads = 4"},
		{func() (CompiledQuery, error) {
			return ddl.CompileSetRole(SetRolePlan{Mode: SetRoleList, Roles: []string{"reader"}})
		}, ModeCommand, "SET ROLE `reader`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileSetDefaultRole(SetDefaultRolePlan{Mode: SetRoleAll, CurrentUser: true})
		}, ModeCommand, "SET DEFAULT ROLE ALL TO CURRENT_USER"},
		{func() (CompiledQuery, error) { return ddl.CompileUse("analytics") }, ModeCommand, "USE `analytics`"},

		// RBAC
		{func() (CompiledQuery, error) {
			return ddl.CompileCreateRole(CreateRolePlan{Names: []string{"r1"}, IfNotExists: true})
		}, ModeCommand, "CREATE ROLE IF NOT EXISTS `r1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDropRole(DropRBACPlan{Names: []string{"r1"}, IfExists: true})
		}, ModeCommand, "DROP ROLE IF EXISTS `r1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileCreateUser(CreateUserPlan{Name: "u1", IfNotExists: true, IdentifiedWith: "sha256_password", IdentifiedBy: "pw", DefaultRoles: []string{"r1"}})
		}, ModeCommand, "CREATE USER IF NOT EXISTS `u1` IDENTIFIED WITH sha256_password BY 'pw' DEFAULT ROLE `r1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileAlterUser(AlterUserPlan{Name: "u1", DefaultRoleNone: true})
		}, ModeCommand, "ALTER USER `u1` DEFAULT ROLE NONE"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDropUser(DropRBACPlan{Names: []string{"u1"}, IfExists: true})
		}, ModeCommand, "DROP USER IF EXISTS `u1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileCreateQuota(CreateQuotaPlan{Name: "q1", Intervals: []QuotaInterval{{Interval: cktype.MustNewInterval(1, cktype.Hour), MaxQueries: 100}}, ToAll: true})
		}, ModeCommand, "CREATE QUOTA `q1` FOR INTERVAL 1 HOUR MAX QUERIES = 100 TO ALL"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDropQuota(DropRBACPlan{Names: []string{"q1"}, IfExists: true})
		}, ModeCommand, "DROP QUOTA IF EXISTS `q1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileCreateRowPolicy(CreateRowPolicyPlan{Name: "rp1", Table: TableRef{Name: "t"}, Restrictive: true, Using: one, ToAll: true})
		}, ModeCommand, "CREATE ROW POLICY `rp1` ON `t` FOR SELECT USING 1 AS RESTRICTIVE TO ALL"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDropRowPolicy(DropRowPolicyPlan{Name: "rp1", Table: TableRef{Name: "t"}, IfExists: true})
		}, ModeCommand, "DROP ROW POLICY IF EXISTS `rp1` ON `t`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileCreateSettingsProfile(CreateSettingsProfilePlan{Name: "sp1", Settings: []Setting{{Key: "max_threads", Value: 2}}, ToRoles: []string{"r1"}})
		}, ModeCommand, "CREATE SETTINGS PROFILE `sp1` SETTINGS max_threads = 2 TO `r1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileDropSettingsProfile(DropRBACPlan{Names: []string{"sp1"}, IfExists: true})
		}, ModeCommand, "DROP SETTINGS PROFILE IF EXISTS `sp1`"},
		{func() (CompiledQuery, error) {
			return ddl.CompileGrant(GrantRevokePlan{Privileges: []string{"SELECT"}, On: &TableRef{Name: "t"}, Grantees: []string{"r1"}, WithGrantOption: true})
		}, ModeCommand, "GRANT SELECT ON `t` TO `r1` WITH GRANT OPTION"},
		{func() (CompiledQuery, error) {
			return ddl.CompileRevoke(GrantRevokePlan{Roles: []string{"r1"}, Grantees: []string{"u1"}})
		}, ModeCommand, "REVOKE `r1` FROM `u1`"},

		// Transactions & Backup
		{ddl.CompileBeginTransaction, ModeCommand, "BEGIN TRANSACTION"},
		{ddl.CompileCommit, ModeCommand, "COMMIT"},
		{ddl.CompileRollback, ModeCommand, "ROLLBACK"},
		{func() (CompiledQuery, error) { return ddl.CompileSetTransactionSnapshot(42) }, ModeCommand, "SET TRANSACTION SNAPSHOT 42"},
		{func() (CompiledQuery, error) {
			return ddl.CompileBackup(BackupRestorePlan{
				Entities:    []BackupEntity{{Kind: BackupTable, Table: TableRef{Database: "db", Name: "t"}}},
				Destination: FuncCall{Name: "Disk", Args: []ExprNode{Literal{Value: "backups"}, Literal{Value: "b.zip"}}},
				Async:       true,
			})
		}, ModeCommand, "BACKUP TABLE `db`.`t` TO Disk('backups', 'b.zip') ASYNC"},
		{func() (CompiledQuery, error) {
			return ddl.CompileRestore(BackupRestorePlan{
				Entities:    []BackupEntity{{Kind: BackupDatabase, Database: "db"}},
				Destination: FuncCall{Name: "Disk", Args: []ExprNode{Literal{Value: "backups"}, Literal{Value: "b.zip"}}},
			})
		}, ModeCommand, "RESTORE DATABASE `db` FROM Disk('backups', 'b.zip')"},
	} {
		q, err := tc.compile()
		q = requireQuery(t, q, err)
		if q.Mode != tc.mode || q.Statement != tc.want {
			t.Fatalf("got (%v, %q), want (%v, %q)", q.Mode, q.Statement, tc.mode, tc.want)
		}
	}
}
