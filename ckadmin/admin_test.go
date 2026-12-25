package ckadmin_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Status     schema.Col[int16]
	RecordedAt schema.Col[time.Time]
}

func TestAdminStatementsAndGuards(t *testing.T) {
	probes := schema.DefineIn("prod", "probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID, t.Status, t.RecordedAt = d.Col("probe_id", schema.String()), d.Col("status", schema.Int16()), d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
	})
	inlineAll := []query.CompileOption{query.WithSettingsMode(query.SettingsInlineAll)}
	for _, tc := range []struct {
		p    query.Executable
		opts []query.CompileOption
		want string
	}{
		{ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).InPartitionID("202612").OnCluster("c").LightweightDeletesSync(2), []query.CompileOption{query.WithSettingsMode(query.SettingsInlineForced)}, "DELETE FROM `prod`.`probes` ON CLUSTER `c` IN PARTITION ID '202612' WHERE `probe_id` = {ckp_1:String} SETTINGS lightweight_deletes_sync = 2"},
		{ckadmin.Optimize(probes, ckadmin.OptimizeOptions{Final: true, Cleanup: true, DeduplicateBy: []expr.AnyExpr{probes.ProbeID}, PartitionID: "202612", OnCluster: "c", Sync: true}).Settings(query.Setting("optimize_throw_if_noop", 1)), inlineAll, "OPTIMIZE TABLE `prod`.`probes` ON CLUSTER `c` PARTITION ID '202612' FINAL CLEANUP DEDUPLICATE BY `probe_id` SETTINGS alter_sync = 1, optimize_throw_if_noop = 1"},
		{ckadmin.KillQuery("req-1").OnCluster("c").Sync(), nil, "KILL QUERY ON CLUSTER `c` WHERE query_id = {ckp_1:String} SYNC"},
		{ckadmin.BeginTransaction(), nil, "BEGIN TRANSACTION"}, {ckadmin.Commit(), nil, "COMMIT"}, {ckadmin.Rollback(), nil, "ROLLBACK"},
		{ckadmin.DropTable(probes, true).OnCluster("c").Sync(), nil, "DROP TABLE IF EXISTS `prod`.`probes` ON CLUSTER `c` SYNC"},
		{ckadmin.AddColumn(probes, "tag", schema.String(), schema.Default(expr.Lit(schema.String(), "none")), schema.Codec(schema.ZSTD(1))).OnCluster("c").Sync(), inlineAll, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` ADD COLUMN IF NOT EXISTS `tag` String DEFAULT 'none' CODEC(ZSTD(1)) SETTINGS alter_sync = 1"},
		{ckadmin.DropColumn(probes, "tag", true).OnCluster("c").Sync(), inlineAll, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` DROP COLUMN IF EXISTS `tag` SETTINGS alter_sync = 1"},
		{ckadmin.DropPartition(probes, "202612").OnCluster("c").Sync(), inlineAll, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` DROP PARTITION ID '202612' SETTINGS alter_sync = 1"},
		{ckadmin.DetachPartition(probes, "202612").OnCluster("c"), nil, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` DETACH PARTITION ID '202612'"},
		{ckadmin.AttachPartition(probes, "202612").OnCluster("c"), nil, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` ATTACH PARTITION ID '202612'"},
	} {
		if p, err := tc.p.ToSQL(tc.opts...); err != nil || p.Statement != tc.want {
			t.Fatalf("got (%q, %v), want %q", p.Statement, err, tc.want)
		}
	}
	createPlan, errCreate := ckadmin.CreateTable(probes, true).OnCluster("c").ToSQL()
	if errCreate != nil || !strings.HasPrefix(createPlan.Statement, "CREATE TABLE IF NOT EXISTS `prod`.`probes` ON CLUSTER `c` (\n") {
		t.Fatalf("CreateTable ON CLUSTER: (%q, %v)", createPlan.Statement, errCreate)
	}
	probesWithTblSet := schema.Define("probes_set", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID, t.RecordedAt = d.Col("probe_id", schema.String()), d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.OrderBy(t.ProbeID)
		d.Settings(schema.Setting("index_granularity", 4096))
	})
	mergedCreate, errMC := query.CompileForTarget(ckadmin.CreateTable(probesWithTblSet, true), query.StdSQLTarget(false), query.Setting("allow_suspicious_low_cardinality_types", 1))
	if errMC != nil || strings.Count(mergedCreate.Statement, "SETTINGS") != 1 || !strings.Contains(mergedCreate.Statement, "index_granularity = 4096, allow_suspicious_low_cardinality_types = 1") {
		t.Fatalf("CreateTable merged single SETTINGS failed: (%q, %v)", mergedCreate.Statement, errMC)
	}
	type TmpTbl struct {
		schema.Table[TmpTbl, schema.CapPlain]
		K schema.Col[string]
	}
	tmp := schema.DefineTemporary("tmp_p", func(t *TmpTbl, d *schema.Def[schema.CapPlain]) { t.K = d.Col("k", schema.String()) })
	var nilStatus *int16
	for _, tc := range []struct {
		sub string
		p   query.Executable
	}{
		{"tainted", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1").And(expr.Opt(nilStatus, probes.Status.Eq)))},
		{"non-empty", ckadmin.LightweightDelete(probes, expr.Omitted())},
		{"both", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).InPartitionID("a").InPartitionExpr(expr.Lit(schema.Int32(), 1))},
		{"out of range", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).LightweightDeletesSync(3)},
		{"", ckadmin.KillQuery("bad'; DROP")},
		{"temporary table DDL cannot use ON CLUSTER", ckadmin.CreateTable(tmp, true).OnCluster("c")},
		{"invalid column", ckadmin.AddColumn(probes, "bad\x00col", schema.String())},
		{"partition ID", ckadmin.DropPartition(probes, "")},
	} {
		if _, err := tc.p.ToSQL(); err == nil || (tc.sub != "" && !strings.Contains(err.Error(), tc.sub)) {
			t.Fatalf("expected %q, got %v", tc.sub, err)
		}
	}
}
