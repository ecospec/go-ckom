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
	"github.com/ecospec/go-ckom/cksql"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/expr"
	"github.com/ecospec/go-ckom/query"
	"github.com/ecospec/go-ckom/schema"
)

const (
	exampleName  = "bluesky-events"
	exampleTitle = "Querying JSON event payloads"
)

type blueskyTable struct {
	schema.Table[blueskyTable, schema.CapPlain]
	Data schema.Col[cktype.JSONDoc]
}

var bluesky = schema.DefineTemporary("bluesky", func(t *blueskyTable, d *schema.Def[schema.CapPlain]) {
	t.Data = d.Col("data", schema.JSON(
		"commit.collection LowCardinality(String)",
		"commit.operation LowCardinality(String)",
		"did String",
		"kind LowCardinality(String)",
		"time_us UInt64",
	))
	d.Engine(schema.Memory())
})

type collectionCount struct {
	Collection string `ch:"collection" json:"collection"`
	Events     uint64 `ch:"events" json:"events"`
	Users      uint64 `ch:"users" json:"users"`
}

type post struct {
	DID    string                  `ch:"did" json:"did"`
	TimeUS uint64                  `ch:"time_us" json:"timeUs,string"`
	Text   cktype.Nullable[string] `ch:"text" json:"text"`
	Commit cktype.JSONDoc          `ch:"commit" json:"commit"`
}

type eventSummary struct {
	ByCollection []collectionCount `json:"byCollection"`
	Posts        []post            `json:"posts"`
}

func summarizeEvents(ctx context.Context, drv ckexec.Executor) (eventSummary, error) {
	const postCollection = "app.bsky.feed.post"
	const likeCollection = "app.bsky.feed.like"

	var cleanupErr error
	summary, err := ckexec.RunInSession(ctx, drv, func(ctx context.Context, session *ckexec.Session) (eventSummary, error) {
		if err := session.CreateTemporaryTable(ctx, bluesky); err != nil {
			return eventSummary{}, err
		}

		insert := query.InsertInto(bluesky)
		for _, event := range []struct {
			did, operation, collection string
			timeUS                     uint64
			record                     map[string]any
		}{
			{"did:plc:alice", "create", postCollection, 1732206349000167, map[string]any{"text": "hello", "langs": []string{"en"}}},
			{"did:plc:bob", "create", likeCollection, 1732206350000000, map[string]any{"subject": "at://did:plc:alice/app.bsky.feed.post/1"}},
			{"did:plc:alice", "create", likeCollection, 1732206351000000, map[string]any{"subject": "at://did:plc:carol/app.bsky.feed.post/2"}},
			{"did:plc:carol", "create", postCollection, 1732206352000000, map[string]any{"text": "bonjour", "langs": []string{"fr"}}},
			{"did:plc:bob", "delete", likeCollection, 1732206353000000, map[string]any{}},
			{"did:plc:alice", "create", "app.bsky.graph.follow", 1732206354000000, map[string]any{"subject": "did:plc:carol"}},
		} {
			raw, err := json.Marshal(map[string]any{
				"kind": "commit", "did": event.did, "time_us": event.timeUS,
				"commit": map[string]any{
					"rev": fmt.Sprintf("rev-%d", event.timeUS), "operation": event.operation,
					"collection": event.collection, "record": event.record,
				},
			})
			if err != nil {
				return eventSummary{}, err
			}
			doc, err := cktype.ParseJSONDoc(raw)
			if err != nil {
				return eventSummary{}, err
			}
			insert = insert.Row(bluesky.Data.Set(doc))
		}
		insertPlan, err := insert.ToSQL(query.WithParamDialect(query.ParamInlineLiteral))
		if err != nil {
			return eventSummary{}, fmt.Errorf("compile seed Bluesky events: %w", err)
		}
		if _, err := ckexec.Run(ctx, session, insertPlan); err != nil {
			return eventSummary{}, fmt.Errorf("seed Bluesky events: %w", err)
		}

		// Hinted typed paths are read directly without dynamic .:Type casts.
		collection := cksql.Expr(cksql.SQL("?.commit.collection", bluesky.Data), schema.String())
		kind := cksql.Expr(cksql.SQL("?.kind", bluesky.Data), schema.String())
		operation := cksql.Expr(cksql.SQL("?.commit.operation", bluesky.Data), schema.String())
		did := cksql.Expr(cksql.SQL("?.did", bluesky.Data), schema.String())
		timeUS := cksql.Expr(cksql.SQL("?.time_us", bluesky.Data), schema.UInt64())

		created := query.From(bluesky).Where(kind.Eq("commit"), operation.Eq("create"))

		count := expr.Count()
		countsQuery := created.
			Select(collection.As("collection"), count.As("events"), expr.UniqExact(did).As("users")).
			GroupBy(collection).
			OrderBy(count.Desc(), collection.Asc())
		byCollection, err := ckexec.ScanStructs[collectionCount](ctx, session, countsQuery)
		if err != nil {
			return eventSummary{}, err
		}

		// Dynamic unhinted path uses expr.JSONPath (.:String) and subobject uses expr.JSONSubobject (.^commit).
		text := expr.JSONPath(bluesky.Data, schema.String(), "commit", "record", "text")
		commit := expr.JSONSubobject(bluesky.Data, "commit")
		postsQuery := created.
			Select(did.As("did"), timeUS.As("time_us"), text.As("text"), commit.As("commit")).
			Where(collection.Eq(postCollection)).
			OrderBy(timeUS.Asc())
		posts, err := ckexec.ScanStructs[post](ctx, session, postsQuery)
		return eventSummary{ByCollection: byCollection.Rows, Posts: posts.Rows}, err
	}, ckexec.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return summary, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, drv ckexec.Executor) error {
	summary, err := summarizeEvents(ctx, drv)
	if err != nil || len(summary.ByCollection)+len(summary.Posts) == 0 {
		return err
	}
	return printJSON(summary)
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

func capture(ctx context.Context) (payload capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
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

	baseSettings := make(map[string]string, len(exampleSettings()))
	for _, kv := range exampleSettings() {
		baseSettings[kv.Key] = fmt.Sprint(kv.Value)
	}
	recorder := &recordingDriver{client: client, base: baseSettings}
	if err := run(ctx, recorder); err != nil {
		return payload, err
	}

	labels := []string{"create bluesky", "insert events", "count created events by collection", "read posts", "drop bluesky"}
	if len(recorder.recorded) != len(labels) {
		return payload, fmt.Errorf("captured %d statements, want %d", len(recorder.recorded), len(labels))
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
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

	var reply string
	switch {
	case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "\nFORMAT JSON"):
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(sql, " GROUP BY ") {
			reply = `{"meta":[{"name":"collection","type":"LowCardinality(String)"},{"name":"events","type":"UInt64"},{"name":"users","type":"UInt64"}],"data":[],"rows":0}`
		} else {
			reply = `{"meta":[{"name":"did","type":"String"},{"name":"time_us","type":"UInt64"},{"name":"text","type":"Nullable(String)"},{"name":"commit","type":"JSON"}],"data":[],"rows":0}`
		}
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "),
		strings.HasPrefix(sql, "INSERT INTO "),
		strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
		reply = "Ok.\n"
	default:
		http.Error(w, fmt.Sprintf("unexpected ClickHouse statement: %q", sql), http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, reply); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func exampleSettings() []query.SettingKV {
	return []query.SettingKV{
		query.Setting("async_insert", 0),
		query.Setting("enable_json_type", 1),
		query.Setting("allow_experimental_json_type", 1),
	}
}

func printJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Println(string(data))
	return err
}

func runLive(ctx context.Context) (err error) {
	client, err := ckhttp.Open(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123")},
		Database:  cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckhttp.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
		Settings:       exampleSettings(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	return run(ctx, client)
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print the example's recorded SQL and parameters without ClickHouse")
	flag.Parse()
	ctx := context.Background()

	if *captureJSON {
		payload, err := capture(ctx)
		if err == nil {
			err = printJSON(payload)
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := runLive(ctx); err != nil {
		log.Fatal(err)
	}
}
