package ckadmin_test

import (
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckadmin"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type ProbesTable struct {
	schema.Table[ProbesTable, schema.CapFinalizable]
	ProbeID    schema.Col[string]
	Status     schema.Col[int16]
	RecordedAt schema.Col[time.Time]
	Day        schema.ComputedCol[cktype.Date]
	RawPayload schema.EphemeralCol[string]
}

type StagingTable struct {
	schema.Table[StagingTable, schema.CapMergeTree]
	ProbeID    schema.Col[string]
	Status     schema.Col[int16]
	RecordedAt schema.Col[time.Time]
}

func newTables() (ProbesTable, StagingTable) {
	probes := schema.DefineIn("prod", "probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		t.Status = d.Col("status", schema.Int16(), schema.Default(expr.Lit(schema.Int16(), 200)))
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		t.Day = d.Materialized("day", schema.Date(), expr.ToDate(t.RecordedAt))
		t.RawPayload = d.Ephemeral("raw_payload", schema.String())
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
		d.OrderBy(t.ProbeID, t.RecordedAt)
	})
	staging := schema.Define("probes_staging", func(t *StagingTable, d *schema.Def[schema.CapMergeTree]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		t.Status = d.Col("status", schema.Int16())
		t.RecordedAt = d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		d.Engine(schema.MergeTree())
		d.OrderBy(t.ProbeID, t.RecordedAt)
	})
	return probes, staging
}

func TestLightweightDeleteAlterDeleteAndAlterUpdate(t *testing.T) {
	probes, _ := newTables()

	// 1. LightweightDelete with explicit PartitionID, OnCluster, LightweightDeletesSync(2), SettingsInlineForced.
	delPlan, err := ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).
		InPartitionID("202612").
		OnCluster("prod_cluster").
		LightweightDeletesSync(2).
		Settings(query.Setting("max_execution_time", 60)).
		ToSQL(query.WithSettingsMode(query.SettingsInlineForced))
	if err != nil {
		t.Fatalf("LightweightDelete failed: %v", err)
	}
	wantDel := "DELETE FROM `prod`.`probes` ON CLUSTER `prod_cluster` IN PARTITION ID '202612' WHERE `probe_id` = {ckp_1:String} SETTINGS lightweight_deletes_sync = 2"
	if delPlan.Statement != wantDel {
		t.Fatalf("LightweightDelete mismatch:\ngot:  %s\nwant: %s", delPlan.Statement, wantDel)
	}
	if delPlan.ForcedSettings["lightweight_deletes_sync"] != 2 {
		t.Fatalf("expected lightweight_deletes_sync=2, got %+v", delPlan.ForcedSettings)
	}

	// 2. AlterDelete with InPartitionExpr + MutationsSync(1).
	altDel, err := ckadmin.AlterDelete(probes, probes.Status.Eq(500)).
		InPartitionExpr(expr.Lit(schema.Int32(), 202612)).
		MutationsSync(1).
		ToSQL(query.WithSettingsMode(query.SettingsInlineAll))
	if err != nil {
		t.Fatalf("AlterDelete failed: %v", err)
	}
	wantAltDel := "ALTER TABLE `prod`.`probes` DELETE IN PARTITION 202612 WHERE `status` = {ckp_1:Int16} SETTINGS mutations_sync = 1"
	if altDel.Statement != wantAltDel {
		t.Fatalf("AlterDelete mismatch:\ngot:  %s\nwant: %s", altDel.Statement, wantAltDel)
	}

	// 3. AlterUpdate with typed assignments (Set + SetDefault without/with schema.Default + SetExpr) + MutationsSync(2).
	updPlan, err := ckadmin.AlterUpdate(
		probes,
		[]schema.Assignment{probes.Status.Set(200), probes.ProbeID.SetDefault()},
		probes.ProbeID.Eq("p1"),
	).InPartitionID("202612").MutationsSync(2).ToSQL()
	if err != nil {
		t.Fatalf("AlterUpdate failed: %v", err)
	}
	wantUpd := "ALTER TABLE `prod`.`probes` UPDATE `status` = {ckp_1:Int16}, `probe_id` = defaultValueOfTypeName('String') IN PARTITION ID '202612' WHERE `probe_id` = {ckp_2:String}"
	if updPlan.Statement != wantUpd {
		t.Fatalf("AlterUpdate mismatch:\ngot:  %s\nwant: %s", updPlan.Statement, wantUpd)
	}
	if updPlan.ForcedSettings["mutations_sync"] != 2 {
		t.Fatalf("expected mutations_sync=2")
	}

	// AlterUpdate SetDefault on column WITH schema.Default(...) emits its default expr, and SetExpr emits RHS expr.
	updExprPlan, err := ckadmin.AlterUpdate(
		probes,
		[]schema.Assignment{
			probes.Status.SetDefault(),
			probes.ProbeID.SetExpr(expr.Upper(probes.ProbeID)),
		},
		probes.ProbeID.Eq("p1"),
	).ToSQL()
	if err != nil {
		t.Fatalf("AlterUpdate SetDefault/SetExpr failed: %v", err)
	}
	wantUpdExpr := "ALTER TABLE `prod`.`probes` UPDATE `status` = 200, `probe_id` = upper(`probe_id`) WHERE `probe_id` = {ckp_1:String}"
	if updExprPlan.Statement != wantUpdExpr {
		t.Fatalf("AlterUpdate SetDefault/SetExpr mismatch:\ngot:  %s\nwant: %s", updExprPlan.Statement, wantUpdExpr)
	}

	// 4. Mandatory non-empty, non-omitted, non-tainted WHERE guards!
	var nilStatus *int16
	taintedWhere := probes.ProbeID.Eq("p1").And(expr.Opt(nilStatus, probes.Status.Eq))
	for _, tc := range []struct {
		name string
		m    ckadmin.Mutation
		sub  string
	}{
		{"TaintedLightweightDelete", ckadmin.LightweightDelete(probes, taintedWhere), "tainted"},
		{"OmittedAlterDelete", ckadmin.AlterDelete(probes, expr.Omitted()), "non-empty WHERE"},
		{"ZeroBoolAlterUpdate", ckadmin.AlterUpdate(probes, []schema.Assignment{probes.Status.Set(1)}, expr.Bool{}), "non-empty WHERE"},
		{"NotOmittedTainted", ckadmin.LightweightDelete(probes, expr.Not(expr.Omitted())), "non-empty WHERE"},
		{"EmptyAssignments", ckadmin.AlterUpdate(probes, nil, probes.ProbeID.Eq("p1")), "at least one"},
		{"DupAssignments", ckadmin.AlterUpdate(probes, []schema.Assignment{probes.Status.Set(1), probes.Status.Set(2)}, probes.ProbeID.Eq("p1")), "duplicate"},
		{"EphemeralAssignment", ckadmin.AlterUpdate(probes, []schema.Assignment{probes.RawPayload.Set("x")}, probes.ProbeID.Eq("p1")), "cannot be updated"},
		{"BothPartitions", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).InPartitionID("a").InPartitionExpr(expr.Lit(schema.Int32(), 1)), "both"},
		{"BadMutationsSync", ckadmin.AlterDelete(probes, probes.ProbeID.Eq("p1")).MutationsSync(3), "out of range"},
		{"BadLWSync", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).LightweightDeletesSync(-1), "out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.m.ToSQL(); err == nil || !strings.Contains(err.Error(), tc.sub) {
				t.Fatalf("expected error containing %q, got %v", tc.sub, err)
			}
		})
	}
}

func TestOptimizePartitionsKillQueryAndTransactions(t *testing.T) {
	probes, staging := newTables()

	// Optimize with struct options.
	optPlan, err := ckadmin.Optimize(probes, ckadmin.OptimizeOptions{
		Final:         true,
		Cleanup:       true,
		Deduplicate:   true,
		DeduplicateBy: []expr.AnyExpr{probes.ProbeID},
		PartitionID:   "202612",
		OnCluster:     "prod_cluster",
		Sync:          true,
	}).Settings(query.Setting("optimize_throw_if_noop", 1)).ToSQL(query.WithSettingsMode(query.SettingsInlineAll))
	if err != nil {
		t.Fatalf("Optimize failed: %v", err)
	}
	wantOpt := "OPTIMIZE TABLE `prod`.`probes` ON CLUSTER `prod_cluster` PARTITION ID '202612' FINAL CLEANUP DEDUPLICATE BY `probe_id` SETTINGS alter_sync = 1, optimize_throw_if_noop = 1"
	if optPlan.Statement != wantOpt {
		t.Fatalf("Optimize mismatch:\ngot:  %s\nwant: %s", optPlan.Statement, wantOpt)
	}

	// Optimize with PartitionExpr.
	optExpr, err := ckadmin.Optimize(probes, ckadmin.OptimizeOptions{
		PartitionExpr: expr.Lit(schema.Int32(), 202612),
		Final:         true,
	}).ToSQL()
	if err != nil || optExpr.Statement != "OPTIMIZE TABLE `prod`.`probes` PARTITION 202612 FINAL" {
		t.Fatalf("Optimize PartitionExpr failed: %q err=%v", optExpr.Statement, err)
	}
	if _, err := ckadmin.Optimize(probes, ckadmin.OptimizeOptions{PartitionID: "a", PartitionExpr: expr.Lit(schema.Int32(), 1)}).ToSQL(); err == nil {
		t.Fatal("expected error when both PartitionID and PartitionExpr are set")
	}

	// DropPartition + ReplacePartition (cross-capability staging -> probes!).
	dropP, err := ckadmin.DropPartition(probes, "202601").OnCluster("prod_cluster").Sync().ToSQL()
	if err != nil || dropP.Statement != "ALTER TABLE `prod`.`probes` ON CLUSTER `prod_cluster` DROP PARTITION ID '202601'" {
		t.Fatalf("DropPartition failed: %q err=%v", dropP.Statement, err)
	}
	repP, err := ckadmin.ReplacePartition(probes, "202612", staging).OnCluster("prod_cluster").ToSQL()
	if err != nil || repP.Statement != "ALTER TABLE `prod`.`probes` ON CLUSTER `prod_cluster` REPLACE PARTITION ID '202612' FROM `probes_staging`" {
		t.Fatalf("ReplacePartition failed: %q err=%v", repP.Statement, err)
	}
	if _, err := ckadmin.DropPartition(probes, "  ").ToSQL(); err == nil {
		t.Fatal("expected error on empty partition ID")
	}

	// KillQuery.
	killPlan, err := ckadmin.KillQuery("req-2026-abc_1").OnCluster("prod_cluster").Sync().ToSQL()
	if err != nil {
		t.Fatalf("KillQuery failed: %v", err)
	}
	if killPlan.Statement != "KILL QUERY ON CLUSTER `prod_cluster` WHERE query_id = {ckp_1:String} SYNC" || len(killPlan.OrderedParams) != 1 || killPlan.OrderedParams[0].HTTPText != "req-2026-abc_1" {
		t.Fatalf("unexpected KillQuery plan: %+v", killPlan)
	}
	if p, err := ckadmin.KillQuery("q1").Async().ToSQL(); err != nil || !strings.HasSuffix(p.Statement, "ASYNC") {
		t.Fatalf("KillQuery Async failed: %v %v", p, err)
	}
	if p, err := ckadmin.KillQuery("q1").Test().ToSQL(); err != nil || !strings.HasSuffix(p.Statement, "TEST") {
		t.Fatalf("KillQuery Test failed: %v %v", p, err)
	}
	if _, err := ckadmin.KillQuery("bad'; DROP TABLE x--").ToSQL(); err == nil {
		t.Fatal("expected KillQuery to reject invalid query_id")
	}

	// Transaction compile primitives.
	for _, tc := range []struct {
		stmt ckadmin.Statement
		want string
	}{
		{ckadmin.BeginTransaction(), "BEGIN TRANSACTION"},
		{ckadmin.Commit(), "COMMIT"},
		{ckadmin.Rollback(), "ROLLBACK"},
		{ckadmin.SetTransactionSnapshot(42), "SET TRANSACTION SNAPSHOT 42"},
	} {
		p, err := tc.stmt.ToSQL()
		if err != nil || p.Statement != tc.want {
			t.Fatalf("tx stmt mismatch: got %q (err=%v), want %q", p.Statement, err, tc.want)
		}
	}
	if _, err := ckadmin.SetTransactionSnapshot(0).ToSQL(); err == nil {
		t.Fatal("expected error for CSN == 0")
	}

	// Settings on PartitionStmt, KillQueryStmt, Statement + Optimize 0-arg / >1-arg + unknown update col.
	if p, err := ckadmin.DropPartition(probes, "202601").Settings(query.Setting("alter_sync", 2)).ToSQL(query.WithSettingsMode(query.SettingsInlineAll)); err != nil || !strings.Contains(p.Statement, "SETTINGS alter_sync = 2") {
		t.Fatalf("DropPartition Settings failed: %v %s", err, p.Statement)
	}
	if p, err := ckadmin.KillQuery("q1").Settings(query.Setting("max_execution_time", 5)).ToSQL(query.WithSettingsMode(query.SettingsInlineAll)); err != nil || !strings.Contains(p.Statement, "SETTINGS max_execution_time = 5") {
		t.Fatalf("KillQuery Settings failed: %v %s", err, p.Statement)
	}
	if p, err := ckadmin.BeginTransaction().Settings(query.Setting("throw_on_unsupported_query_inside_transaction", 1)).ToSQL(query.WithSettingsMode(query.SettingsInlineAll)); err != nil || !strings.Contains(p.Statement, "SETTINGS throw_on_unsupported_query_inside_transaction = 1") {
		t.Fatalf("Statement Settings failed: %v %s", err, p.Statement)
	}
	if p, err := ckadmin.Optimize(probes).ToSQL(); err != nil || p.Statement != "OPTIMIZE TABLE `prod`.`probes`" {
		t.Fatalf("0-arg Optimize failed: %v %s", err, p.Statement)
	}
	if _, err := ckadmin.Optimize(probes, ckadmin.OptimizeOptions{}, ckadmin.OptimizeOptions{}).ToSQL(); err == nil {
		t.Fatal("expected error for >1 OptimizeOptions")
	}
	if _, err := ckadmin.AlterUpdate(probes, []schema.Assignment{{Column: "nonexistent"}}, probes.ProbeID.Eq("p1")).ToSQL(); err == nil {
		t.Fatal("expected error for unknown column in AlterUpdate")
	}

	// DetachPartition & AttachPartition (MergeTreeCap).
	detP, err := ckadmin.DetachPartition(probes, "202601").OnCluster("prod_cluster").Sync().ToSQL()
	if err != nil || detP.Statement != "ALTER TABLE `prod`.`probes` ON CLUSTER `prod_cluster` DETACH PARTITION ID '202601'" || detP.ForcedSettings["alter_sync"] != 1 {
		t.Fatalf("DetachPartition failed: %q err=%v forced=%+v", detP.Statement, err, detP.ForcedSettings)
	}
	attP, err := ckadmin.AttachPartition(staging, "202602").ToSQL()
	if err != nil || attP.Statement != "ALTER TABLE `probes_staging` ATTACH PARTITION ID '202602'" {
		t.Fatalf("AttachPartition failed: %q err=%v", attP.Statement, err)
	}
	if _, err := ckadmin.DetachPartition(probes, "").ToSQL(); err == nil {
		t.Fatal("expected error for empty partition ID on DetachPartition")
	}

	// ExistsTable & ExistsTemporaryTable.
	exPlan, err := ckadmin.ExistsTable("probes").Database("prod").Settings(query.Setting("max_execution_time", 5)).ToSQL(query.WithSettingsMode(query.SettingsInlineAll))
	if err != nil || exPlan.Statement != "EXISTS TABLE `prod`.`probes` SETTINGS max_execution_time = 5" {
		t.Fatalf("ExistsTable failed: %q err=%v", exPlan.Statement, err)
	}
	exTmpPlan, err := ckadmin.ExistsTemporaryTable("scratch_keys").ToSQL()
	if err != nil || exTmpPlan.Statement != "EXISTS TEMPORARY TABLE `scratch_keys`" {
		t.Fatalf("ExistsTemporaryTable failed: %q err=%v", exTmpPlan.Statement, err)
	}
	if _, err := ckadmin.ExistsTemporaryTable("scratch_keys").Database("prod").ToSQL(); err == nil {
		t.Fatal("expected error when Database is set on ExistsTemporaryTable")
	}

	// DropView.
	dvPlan, err := ckadmin.DropView("probes_mv", true).Database("prod").OnCluster("prod_cluster").Sync().ToSQL()
	if err != nil || dvPlan.Statement != "DROP VIEW IF EXISTS `prod`.`probes_mv` ON CLUSTER `prod_cluster` SYNC" {
		t.Fatalf("DropView failed: %q err=%v", dvPlan.Statement, err)
	}
	dvSimple, err := ckadmin.DropView("probes_mv").ToSQL()
	if err != nil || dvSimple.Statement != "DROP VIEW `probes_mv`" {
		t.Fatalf("DropView simple failed: %q err=%v", dvSimple.Statement, err)
	}
}
