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
	ProbeID schema.Col[string]
}
type planner interface{ ToSQL(...query.CompileOption) (query.CompiledPlan, error) }
type sqlCase struct {
	p    planner
	opts []query.CompileOption
	want string
}

func newTables() (ProbesTable, StagingTable) {
	probes := schema.DefineIn("prod", "probes", func(t *ProbesTable, d *schema.Def[schema.CapFinalizable]) {
		t.ProbeID, t.Status, t.RecordedAt = d.Col("probe_id", schema.String()), d.Col("status", schema.Int16(), schema.Default(expr.Lit(schema.Int16(), 200))), d.Col("recorded_at", schema.DateTime64(3, "UTC"))
		t.Day, t.RawPayload = d.Materialized("day", schema.Date(), expr.ToDate(t.RecordedAt)), d.Ephemeral("raw_payload", schema.String())
		d.Engine(schema.ReplacingMergeTree(t.RecordedAt))
	})
	return probes, schema.Define("probes_staging", func(t *StagingTable, d *schema.Def[schema.CapMergeTree]) { t.ProbeID = d.Col("probe_id", schema.String()); d.Engine(schema.MergeTree()) })
}
func checkPlans(t *testing.T, cases []sqlCase) {
	t.Helper()
	for _, tc := range cases {
		if p, err := tc.p.ToSQL(tc.opts...); err != nil || p.Statement != tc.want {
			t.Fatalf("got (%q, %v), want %q", p.Statement, err, tc.want)
		}
	}
}
func checkErrs(t *testing.T, sub string, ps ...planner) {
	t.Helper()
	for _, p := range ps {
		if _, err := p.ToSQL(); err == nil || (sub != "" && !strings.Contains(err.Error(), sub)) {
			t.Fatalf("expected %q, got %v", sub, err)
		}
	}
}

func TestMutationsAndGuards(t *testing.T) {
	probes, _ := newTables()
	checkPlans(t, []sqlCase{
		{ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).InPartitionID("202612").OnCluster("c").LightweightDeletesSync(2).Settings(query.Setting("max_execution_time", 60)), []query.CompileOption{query.WithSettingsMode(query.SettingsInlineForced)}, "DELETE FROM `prod`.`probes` ON CLUSTER `c` IN PARTITION ID '202612' WHERE `probe_id` = {ckp_1:String} SETTINGS lightweight_deletes_sync = 2"},
		{ckadmin.AlterDelete(probes, probes.Status.Eq(500)).InPartitionExpr(expr.Lit(schema.Int32(), 202612)).MutationsSync(1), []query.CompileOption{query.WithSettingsMode(query.SettingsInlineAll)}, "ALTER TABLE `prod`.`probes` DELETE IN PARTITION 202612 WHERE `status` = {ckp_1:Int16} SETTINGS mutations_sync = 1"},
		{ckadmin.AlterUpdate(probes, []schema.Assignment{probes.Status.Set(200), probes.ProbeID.SetDefault()}, probes.ProbeID.Eq("p1")).InPartitionID("202612").MutationsSync(2), nil, "ALTER TABLE `prod`.`probes` UPDATE `status` = {ckp_1:Int16}, `probe_id` = defaultValueOfTypeName('String') IN PARTITION ID '202612' WHERE `probe_id` = {ckp_2:String}"},
		{ckadmin.AlterUpdate(probes, []schema.Assignment{probes.Status.SetDefault(), probes.ProbeID.SetExpr(expr.Upper(probes.ProbeID))}, probes.ProbeID.Eq("p1")), nil, "ALTER TABLE `prod`.`probes` UPDATE `status` = 200, `probe_id` = upper(`probe_id`) WHERE `probe_id` = {ckp_1:String}"},
	})
	var nilStatus *int16
	checkErrs(t, "tainted", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1").And(expr.Opt(nilStatus, probes.Status.Eq))))
	checkErrs(t, "non-empty WHERE", ckadmin.AlterDelete(probes, expr.Omitted()), ckadmin.AlterUpdate(probes, []schema.Assignment{probes.Status.Set(1)}, expr.Bool{}), ckadmin.LightweightDelete(probes, expr.Not(expr.Omitted())))
	checkErrs(t, "at least one", ckadmin.AlterUpdate(probes, nil, probes.ProbeID.Eq("p1")))
	checkErrs(t, "duplicate", ckadmin.AlterUpdate(probes, []schema.Assignment{probes.Status.Set(1), probes.Status.Set(2)}, probes.ProbeID.Eq("p1")))
	checkErrs(t, "cannot be updated", ckadmin.AlterUpdate(probes, []schema.Assignment{probes.RawPayload.Set("x")}, probes.ProbeID.Eq("p1")))
	checkErrs(t, "not found", ckadmin.AlterUpdate(probes, []schema.Assignment{{Column: "nope"}}, probes.ProbeID.Eq("p1")))
	checkErrs(t, "both", ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).InPartitionID("a").InPartitionExpr(expr.Lit(schema.Int32(), 1)))
	checkErrs(t, "out of range", ckadmin.AlterDelete(probes, probes.ProbeID.Eq("p1")).MutationsSync(3), ckadmin.LightweightDelete(probes, probes.ProbeID.Eq("p1")).LightweightDeletesSync(-1))
}

func TestOptimizePartitionsViewsKillAndTx(t *testing.T) {
	probes, staging := newTables()
	inlineAll := []query.CompileOption{query.WithSettingsMode(query.SettingsInlineAll)}
	checkPlans(t, []sqlCase{
		{ckadmin.Optimize(probes, ckadmin.OptimizeOptions{Final: true, Cleanup: true, Deduplicate: true, DeduplicateBy: []expr.AnyExpr{probes.ProbeID}, PartitionID: "202612", OnCluster: "c", Sync: true}).Settings(query.Setting("optimize_throw_if_noop", 1)), inlineAll, "OPTIMIZE TABLE `prod`.`probes` ON CLUSTER `c` PARTITION ID '202612' FINAL CLEANUP DEDUPLICATE BY `probe_id` SETTINGS alter_sync = 1, optimize_throw_if_noop = 1"},
		{ckadmin.Optimize(probes, ckadmin.OptimizeOptions{PartitionExpr: expr.Lit(schema.Int32(), 202612)}), nil, "OPTIMIZE TABLE `prod`.`probes` PARTITION 202612"},
		{ckadmin.DropPartition(probes, "202601").OnCluster("c").Sync(), nil, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` DROP PARTITION ID '202601'"},
		{ckadmin.DetachPartition(probes, "202601").Sync(), nil, "ALTER TABLE `prod`.`probes` DETACH PARTITION ID '202601'"},
		{ckadmin.AttachPartition(staging, "202602"), nil, "ALTER TABLE `probes_staging` ATTACH PARTITION ID '202602'"},
		{ckadmin.ReplacePartition(probes, "202612", staging).OnCluster("c"), nil, "ALTER TABLE `prod`.`probes` ON CLUSTER `c` REPLACE PARTITION ID '202612' FROM `probes_staging`"},
		{ckadmin.ExistsTable("probes").Database("prod").Settings(query.Setting("max_execution_time", 5)), inlineAll, "EXISTS TABLE `prod`.`probes` SETTINGS max_execution_time = 5"},
		{ckadmin.ExistsTemporaryTable("tmp"), nil, "EXISTS TEMPORARY TABLE `tmp`"},
		{ckadmin.DropView("mv", true).Database("prod").OnCluster("c").Sync(), nil, "DROP VIEW IF EXISTS `prod`.`mv` ON CLUSTER `c` SYNC"},
		{ckadmin.KillQuery("req-1").OnCluster("c").Sync(), nil, "KILL QUERY ON CLUSTER `c` WHERE query_id = {ckp_1:String} SYNC"},
		{ckadmin.KillQuery("q1").Async(), nil, "KILL QUERY WHERE query_id = {ckp_1:String} ASYNC"},
		{ckadmin.KillQuery("q1").Test(), nil, "KILL QUERY WHERE query_id = {ckp_1:String} TEST"},
		{ckadmin.BeginTransaction(), nil, "BEGIN TRANSACTION"},
		{ckadmin.Commit(), nil, "COMMIT"},
		{ckadmin.Rollback(), nil, "ROLLBACK"},
		{ckadmin.SetTransactionSnapshot(42), nil, "SET TRANSACTION SNAPSHOT 42"},
	})
	checkErrs(t, "",
		ckadmin.Optimize(probes, ckadmin.OptimizeOptions{PartitionID: "a", PartitionExpr: expr.Lit(schema.Int32(), 1)}),
		ckadmin.DropPartition(probes, " "), ckadmin.ExistsTemporaryTable("tmp").Database("prod"), ckadmin.KillQuery("bad'; DROP"), ckadmin.SetTransactionSnapshot(0))
}
