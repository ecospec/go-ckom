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
	Signal  schema.Col[cktype.Decimal]
	Status  schema.Col[int16]
}

var probes = schema.DefineTemporary("probes", func(t *probesTable, d *schema.Def[schema.CapPlain]) {
	t.ProbeID = d.Col("probe_id", schema.String())
	t.Signal = d.Col("signal", schema.Decimal(20, 5))
	t.Status = d.Col("status", schema.Int16())
	d.Engine(schema.Memory())
})

type probeTotal struct {
	ProbeID   string         `json:"probe_id"`
	Total     cktype.Decimal `json:"total"`
	TotalType string         `json:"total_type"`
}

func totalsQuery() (query.Query[schema.CapPlain], *ckexec.RowPlan[probeTotal]) {
	total := expr.Sum(probes.Signal).Cast(schema.Decimal(38, 5))
	totalCol := total.As("total")
	totalTypeCol := expr.Call("toTypeName", schema.String(), total).As("total_type")
	q := query.From(probes).
		Select(probes.ProbeID, totalCol, totalTypeCol).
		Where(probes.Status.Eq(1)).
		GroupBy(probes.ProbeID).
		OrderBy(total.Desc(), probes.ProbeID.Asc()).
		Limit(20)
	rp := ckexec.Bind(func(b *ckexec.Binder[probeTotal], row *probeTotal) {
		b.Bind(probes.ProbeID, &row.ProbeID)
		b.Bind(totalCol, &row.Total)
		b.Bind(totalTypeCol, &row.TotalType)
	})
	return q, rp
}

func queryTotals(ctx context.Context, drv ckexec.Executor) ([]probeTotal, error) {
	var cleanupErr error
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]probeTotal, error) {
		if err := session.CreateTemporaryTable(ctx, probes); err != nil {
			return nil, err
		}
		insPlan, err := query.InsertInto(probes).
			Row(probes.ProbeID.Set("alpha"), probes.Signal.Set(cktype.MustParseDecimal("1.10001")), probes.Status.Set(1)).
			Row(probes.ProbeID.Set("alpha"), probes.Signal.Set(cktype.MustParseDecimal("2.20002")), probes.Status.Set(1)).
			Row(probes.ProbeID.Set("beta"), probes.Signal.Set(cktype.MustParseDecimal("9.99999")), probes.Status.Set(0)).
			ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, insPlan); err != nil {
			return nil, err
		}
		q, rp := totalsQuery()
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
	rows, err := queryTotals(ctx, client)
	if err = errors.Join(err, client.Close()); err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rows)
}
