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
	exampleName  = "website-analytics"
	exampleTitle = "Website pageviews and distinct visitors"
)

type websiteEventsTable struct {
	schema.Table[websiteEventsTable, schema.CapPlain]
	SiteID    schema.Col[string]
	UserID    schema.Col[string]
	Name      schema.Col[string]
	Pathname  schema.Col[string]
	Timestamp schema.Col[time.Time]
}

var events = schema.DefineTemporary("website_events", func(t *websiteEventsTable, d *schema.Def[schema.CapPlain]) {
	t.SiteID = d.Col("site_id", schema.String())
	t.UserID = d.Col("user_id", schema.String())
	t.Name = d.Col("name", schema.String())
	t.Pathname = d.Col("pathname", schema.String())
	t.Timestamp = d.Col("timestamp", schema.DateTime64(3, "UTC"))
	d.Engine(schema.Memory())
})

type pageStats struct {
	Pathname  string `ch:"pathname" json:"pathname"`
	Pageviews uint64 `ch:"pageviews" json:"pageviews"`
	Visitors  uint64 `ch:"visitors" json:"visitors"`
}

func analyticsWindow() (time.Time, time.Time) {
	from := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 0, 1)
}

func seedEvents(ctx context.Context, drv ckexec.Executor) error {
	from, to := analyticsWindow()
	noon := from.Add(12 * time.Hour)
	insert := query.InsertInto(events)
	for _, event := range []struct {
		site, user, kind, path string
		at                     time.Time
	}{
		{"example.com", "alice", "pageview", "/", from},
		{"example.com", "alice", "pageview", "/", noon},
		{"example.com", "bob", "pageview", "/", to.Add(-time.Millisecond)},
		{"example.com", "alice", "pageview", "/pricing", noon},
		{"example.com", "before", "pageview", "/", from.Add(-time.Millisecond)},
		{"example.com", "at-end", "pageview", "/", to},
		{"other.example", "other", "pageview", "/", noon},
		{"example.com", "custom", "signup", "/", noon},
	} {
		insert = insert.Row(
			events.SiteID.Set(event.site),
			events.UserID.Set(event.user),
			events.Name.Set(event.kind),
			events.Pathname.Set(event.path),
			events.Timestamp.Set(event.at),
		)
	}
	plan, err := insert.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
	if err != nil {
		return err
	}
	_, err = ckexec.Run(ctx, drv, plan)
	return err
}

func queryAnalytics(ctx context.Context, drv ckexec.Executor, site string, from, to time.Time) ([]pageStats, error) {
	if _, err := cktype.NewDateTime64(from, 3, cktype.WithExactSubseconds()); err != nil {
		return nil, err
	}
	if _, err := cktype.NewDateTime64(to, 3, cktype.WithExactSubseconds()); err != nil {
		return nil, err
	}
	q := query.From(events).
		Select(events.Pathname, expr.Count().As("pageviews"), expr.UniqExact(events.UserID).As("visitors")).
		Where(
			events.SiteID.Eq(site),
			events.Name.Eq("pageview"),
			events.Timestamp.Gte(from),
			events.Timestamp.Lt(to),
		).
		GroupBy(events.Pathname).
		OrderBy(events.Pathname.Asc())
	res, err := ckexec.ScanStructs[pageStats](ctx, drv, q)
	return res.Rows, err
}

func withEvents(ctx context.Context, drv ckexec.Executor, use func(context.Context, *ckexec.Session) error) error {
	var cleanupErr error
	_, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) (struct{}, error) {
		if err := session.CreateTemporaryTable(ctx, events); err != nil {
			return struct{}{}, err
		}
		if err := seedEvents(ctx, session); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, use(ctx, session)
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	var result []pageStats
	err := withEvents(ctx, drv, func(ctx context.Context, session *ckexec.Session) (err error) {
		from, to := analyticsWindow()
		result, err = queryAnalytics(ctx, session, "example.com", from, to)
		return err
	})
	if err != nil {
		return err
	}
	if out, ok := ctx.Value(outputKey{}).(io.Writer); ok {
		return printJSON(out, result)
	}
	return nil
}

func exampleSettings() []query.SettingKV {
	return []query.SettingKV{query.Setting("async_insert", 0)}
}

const capturedRows = `{
	"meta":[{"name":"pathname","type":"String"},{"name":"pageviews","type":"UInt64"},{"name":"visitors","type":"UInt64"}],
	"data":[{"pathname":"/","pageviews":"3","visitors":"2"},{"pathname":"/pricing","pageviews":"1","visitors":"1"}],
	"rows":2
}`

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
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

type outputKey struct{}

func printJSON(w io.Writer, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(body, '\n'))
	return err
}

func capture(ctx context.Context) (payload capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(captureResponse))
	defer server.Close()

	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints:      []string{server.URL},
		DisableProxy:   true,
		DefaultFormat:  "JSON",
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return payload, err
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	recorder := &recordingDriver{client: client, base: map[string]string{"async_insert": "0"}}
	if err := run(ctx, recorder); err != nil {
		return payload, err
	}

	labels := []string{"create_website_events", "insert_website_events", "query_pageviews", "drop_website_events"}
	if len(recorder.recorded) != len(labels) {
		return payload, fmt.Errorf("captured %d statements, want %d", len(recorder.recorded), len(labels))
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for i, op := range recorder.recorded {
		params := make(map[string]string, len(op.plan.OrderedParams))
		for _, p := range op.plan.OrderedParams {
			params[p.Name] = p.HTTPText
		}
		payload.Statements = append(payload.Statements, captureStatement{
			Label:    labels[i],
			SQL:      op.plan.Statement,
			Params:   params,
			Settings: op.settings,
			Format:   op.format,
		})
	}
	return payload, nil
}

func captureResponse(w http.ResponseWriter, r *http.Request) {
	sql := r.URL.Query().Get("query")
	if sql == "" {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data;") {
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
	response := "Ok."
	switch {
	case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "FORMAT JSON"):
		response = capturedRows
		w.Header().Set("Content-Type", "application/json")
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "),
		strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
	default:
		http.Error(w, "unexpected ClickHouse statement", http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, response); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func connectAndRun(ctx context.Context) (err error) {
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		Database:       cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(context.WithValue(ctx, outputKey{}, os.Stdout), client)
}

func execute(captureJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return printJSON(os.Stdout, payload)
	}
	return connectAndRun(ctx)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded ClickHouse requests without a database")
	flag.Parse()
	if err := execute(*captureJSON); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
