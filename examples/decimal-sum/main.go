package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	name  = "decimal-sum"
	title = "Exact Decimal totals"
)

const selectResponse = `{
	"meta":[{"name":"probe_id","type":"String"},{"name":"total","type":"Decimal(38, 5)"},{"name":"total_type","type":"String"}],
	"data":[{"probe_id":"alpha","total":"3.30003","total_type":"Decimal(38, 5)"}],
	"rows":1
}`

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

func queryTotals(ctx context.Context, drv ckexec.Executor) ([]probeTotal, error) {
	var cleanupErr error
	rows, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) ([]probeTotal, error) {
		if err := session.CreateTemporaryTable(ctx, probes); err != nil {
			return nil, err
		}

		insert := query.InsertInto(probes)
		for _, row := range []struct {
			probeID string
			signal  string
			status  int16
		}{
			{"alpha", "1.10001", 1},
			{"alpha", "2.20002", 1},
			{"beta", "9.99999", 0},
		} {
			value, err := cktype.ParseDecimal(row.signal)
			if err != nil {
				return nil, err
			}
			insert = insert.Row(
				probes.ProbeID.Set(row.probeID),
				probes.Signal.Set(value),
				probes.Status.Set(row.status),
			)
		}
		insertPlan, err := insert.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return nil, err
		}
		if _, err := ckexec.Run(ctx, session, insertPlan); err != nil {
			return nil, err
		}

		total := expr.Sum(probes.Signal).Cast(schema.Decimal(38, 5))
		totalType := expr.Call("toTypeName", schema.String(), total)
		totalCol := total.As("total")
		totalTypeCol := totalType.As("total_type")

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
		res, err := ckexec.QueryMapped(ctx, session, q, rp)
		return res.Rows, err
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	rows, err := queryTotals(ctx, drv)
	if err != nil {
		return err
	}
	if out, ok := ctx.Value(outputKey{}).(io.Writer); ok {
		return writeJSON(out, rows)
	}
	return nil
}

type capturePayload struct {
	Name       string              `json:"name"`
	Title      string              `json:"title"`
	Transport  string              `json:"transport"`
	Statements []capturedStatement `json:"statements"`
}

type capturedStatement struct {
	Label    string            `json:"label"`
	SQL      string            `json:"sql"`
	Params   map[string]string `json:"params"`
	Settings map[string]string `json:"settings"`
	Format   string            `json:"format"`
}

type recordedOp struct {
	plan     query.CompiledPlan
	settings map[string]string
	format   string
}

type recordingDriver struct {
	client   *ckhttp.Client
	base     map[string]string
	mu       sync.Mutex
	recorded []recordedOp
}

func (r *recordingDriver) Capabilities() ckexec.DriverCap   { return r.client.Capabilities() }
func (r *recordingDriver) CompileTarget() query.CompileTarget { return r.client.CompileTarget() }

func (r *recordingDriver) record(plan query.CompiledPlan, sessionSettings []query.SettingKV, format string, opts []ckexec.ExecOption) {
	cfg := ckexec.ResolveExecOptions(opts...)
	settings := make(map[string]string, len(r.base)+len(sessionSettings)+len(plan.ForcedSettings)+len(plan.UserSettings)+len(cfg.Settings))
	maps.Copy(settings, r.base)
	for _, kv := range sessionSettings {
		settings[kv.Key] = fmt.Sprint(kv.Value)
	}
	for k, v := range plan.EffectiveSettings() {
		settings[k] = fmt.Sprint(v)
	}
	for k, v := range cfg.Settings {
		settings[k] = fmt.Sprint(v)
	}
	r.mu.Lock()
	r.recorded = append(r.recorded, recordedOp{plan: plan, settings: settings, format: format})
	r.mu.Unlock()
}

func (r *recordingDriver) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	r.record(plan, nil, "JSON", opts)
	return r.client.QueryBlocks(ctx, plan, opts...)
}

func (r *recordingDriver) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	r.record(plan, nil, "", opts)
	return r.client.ExecPlan(ctx, plan, opts...)
}

func (r *recordingDriver) OpenSession(ctx context.Context, cfg ckexec.SessionConfig) (ckexec.SessionHandle, error) {
	h, err := r.client.OpenSession(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &recordingSession{parent: r, handle: h, settings: cfg.Settings}, nil
}

type recordingSession struct {
	parent   *recordingDriver
	handle   ckexec.SessionHandle
	settings []query.SettingKV
}

func (s *recordingSession) SessionID() string                  { return s.handle.SessionID() }
func (s *recordingSession) Capabilities() ckexec.DriverCap     { return s.handle.Capabilities() }
func (s *recordingSession) CompileTarget() query.CompileTarget { return s.handle.CompileTarget() }
func (s *recordingSession) Retire() error                      { return s.handle.Retire() }
func (s *recordingSession) Close() error                       { return s.handle.Close() }

func (s *recordingSession) QueryBlocks(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.BlockStream, error) {
	s.parent.record(plan, s.settings, "JSON", opts)
	return s.handle.QueryBlocks(ctx, plan, opts...)
}

func (s *recordingSession) ExecPlan(ctx context.Context, plan query.CompiledPlan, opts ...ckexec.ExecOption) (ckexec.ExecSummary, error) {
	s.parent.record(plan, s.settings, "", opts)
	return s.handle.ExecPlan(ctx, plan, opts...)
}

func capture(ctx context.Context) (_ capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
	defer server.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:      []string{server.URL},
		DisableProxy:   true,
		DefaultFormat:  "JSON",
		RequestTimeout: 30 * time.Second,
		Settings:       []query.SettingKV{query.Setting("async_insert", 0)},
	})
	if err != nil {
		return capturePayload{}, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	recorder := &recordingDriver{client: client, base: map[string]string{"async_insert": "0"}}
	if err := run(ctx, recorder); err != nil {
		return capturePayload{}, err
	}

	labels := []string{"create probes", "insert probes", "select probes", "drop probes"}
	if len(recorder.recorded) != len(labels) {
		return capturePayload{}, fmt.Errorf("captured %d statements, want %d", len(recorder.recorded), len(labels))
	}
	payload := capturePayload{Name: name, Title: title, Transport: "http", Statements: make([]capturedStatement, 0, len(labels))}
	for i, op := range recorder.recorded {
		params := make(map[string]string, len(op.plan.OrderedParams))
		for _, p := range op.plan.OrderedParams {
			params[p.Name] = p.HTTPText
		}
		payload.Statements = append(payload.Statements, capturedStatement{
			Label:    labels[i],
			SQL:      op.plan.Statement,
			Params:   params,
			Settings: op.settings,
			Format:   op.format,
		})
	}
	return payload, nil
}

func serveCapture(w http.ResponseWriter, r *http.Request) {
	sql := r.URL.Query().Get("query")
	if sql == "" {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = r.PostForm.Get("query")
		} else {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = string(body)
		}
	}

	response := "Ok.\n"
	switch {
	case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "FORMAT JSON"):
		w.Header().Set("Content-Type", "application/json")
		response = selectResponse
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "),
		strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
	default:
		http.Error(w, "unexpected capture statement", http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, response); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

type outputKey struct{}

func writeJSON(out io.Writer, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = out.Write(append(data, '\n'))
	return err
}

func execute(ctx context.Context, captureJSON bool, out io.Writer) (err error) {
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return writeJSON(out, payload)
	}
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Database:  cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		DisableProxy:   true,
		DefaultFormat:  "JSON",
		RequestTimeout: 30 * time.Second,
		Settings:       []query.SettingKV{query.Setting("async_insert", 0)},
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(context.WithValue(ctx, outputKey{}, out), client)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print the recorded SQL and parameters without connecting to ClickHouse")
	flag.Parse()
	if err := execute(context.Background(), *captureJSON, os.Stdout); err != nil {
		log.Fatal(err)
	}
}
