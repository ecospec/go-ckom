package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

type probesTable struct {
	schema.Table[probesTable, schema.CapPlain]
	ProbeID schema.Col[string]
}

type missionsTable struct {
	schema.Table[missionsTable, schema.CapPlain]
	ProbeID schema.Col[string]
	Name    schema.Col[string]
}

var (
	probes = schema.DefineTemporary("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		d.Engine(schema.Memory())
	})
	missions = schema.DefineTemporary("missions", func(t *missionsTable, d *schema.Def[schema.CapPlain]) {
		t.ProbeID = d.Col("probe_id", schema.String())
		t.Name = d.Col("name", schema.String())
		d.Engine(schema.Memory())
	})
)

type probeMission struct {
	ProbeID string                  `json:"probe_id"`
	Mission cktype.Nullable[string] `json:"mission"`
	Matched bool                    `json:"matched"`
}

func missionsQuery() (query.Query[schema.CapPlain], *ckexec.RowPlan[probeMission]) {
	mission := expr.Nullable(missions.Name).As("mission")
	matched := missions.ProbeID.IsNotNull().As("matched")
	q := query.From(probes).
		LeftJoin(missions, probes.ProbeID.EqExpr(missions.ProbeID)).
		Select(probes.ProbeID, mission, matched).
		OrderBy(probes.ProbeID.Asc()).
		Limit(10)
	rp := ckexec.Bind(func(b *ckexec.Binder[probeMission], row *probeMission) {
		b.Bind(probes.ProbeID, &row.ProbeID)
		b.Bind(mission, &row.Mission)
		b.Bind(matched, &row.Matched)
	})
	return q, rp
}

func queryMissions(ctx context.Context, drv ckexec.Executor) ([]probeMission, error) {
	var cleanupErr error
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]probeMission, error) {
		if err := session.CreateTemporaryTable(ctx, probes); err != nil {
			return nil, err
		}
		if err := session.CreateTemporaryTable(ctx, missions); err != nil {
			return nil, err
		}
		probesPlan, err := query.InsertInto(probes).
			Row(probes.ProbeID.Set("alpha")).
			Row(probes.ProbeID.Set("beta")).
			Row(probes.ProbeID.Set("gamma")).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, probesPlan); err != nil {
			return nil, err
		}
		missionsPlan, err := query.InsertInto(missions).
			Row(missions.ProbeID.Set("alpha"), missions.Name.Set("Voyager")).
			Row(missions.ProbeID.Set("gamma"), missions.Name.Set("")).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, missionsPlan); err != nil {
			return nil, err
		}
		q, rp := missionsQuery()
		res, err := ckexec.QueryMapped(ctx, session, q, rp)
		return res.Rows, err
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return rows, errors.Join(err, cleanupErr)
}

func main() {
	if err := runMain(); err != nil {
		log.Fatal(err)
	}
}

func runMain() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:     []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:      os.Getenv("CKOM_DATABASE"),
		Auth:          ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
		DefaultFormat: "JSON",
	})
	if err != nil {
		return err
	}
	rows, err := queryMissions(ctx, client)
	if err = errors.Join(err, client.Close()); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rows)
}
