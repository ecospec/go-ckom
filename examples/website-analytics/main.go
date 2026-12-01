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
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
	"github.com/MunMunMiao/go-ckom/fn"
)

const (
	exampleName  = "website-analytics"
	exampleTitle = "Website pageviews and distinct visitors"
)

var (
	eventSchema = ckom.NewTableBuilder("website_events", ckom.NewMemory())
	siteID      = ckom.AddColumn(eventSchema, ckom.Column("site_id", ckom.String()))
	userID      = ckom.AddColumn(eventSchema, ckom.Column("user_id", ckom.String()))
	eventKind   = ckom.AddColumn(eventSchema, ckom.Column("name", ckom.String()))
	pathname    = ckom.AddColumn(eventSchema, ckom.Column("pathname", ckom.String()))
	timestamp   = ckom.AddColumn(eventSchema, ckom.Column("timestamp", ckom.DateTime64(3, "UTC")))
	events      = eventSchema.Build()
)

type pageStats struct {
	Pathname  string `db:"pathname" json:"pathname"`
	Pageviews uint64 `db:"pageviews" json:"pageviews"`
	Visitors  uint64 `db:"visitors" json:"visitors"`
}

func analyticsWindow() (time.Time, time.Time) {
	from := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	return from, from.AddDate(0, 0, 1)
}

func seedEvents(ctx context.Context, runner ckom.Runner) error {
	from, to := analyticsWindow()
	noon := from.Add(12 * time.Hour)
	insert := ckom.Insert(events)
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
		at, err := cktype.NewDateTime64(event.at, 3)
		if err != nil {
			return err
		}
		insert = insert.Values(ckom.Value(siteID, event.site), ckom.Value(userID, event.user),
			ckom.Value(eventKind, event.kind), ckom.Value(pathname, event.path), ckom.Value(timestamp, at))
	}
	return insert.Exec(ctx, runner)
}

func queryAnalytics(ctx context.Context, runner ckom.Runner, site string, from, to time.Time) ([]pageStats, error) {
	start, err := cktype.NewDateTime64(from, 3, cktype.WithExactSubseconds())
	if err != nil {
		return nil, err
	}
	end, err := cktype.NewDateTime64(to, 3, cktype.WithExactSubseconds())
	if err != nil {
		return nil, err
	}
	return ckom.From(events).
		Where(ckom.Eq(siteID, site), ckom.Eq(eventKind, "pageview"), ckom.Gte(timestamp, start), ckom.Lt(timestamp, end)).
		GroupBy(pathname).OrderBy(ckom.Asc(pathname)).
		ScanStructs[pageStats](pathname, ckom.As(fn.Count(), "pageviews"), ckom.As(fn.UniqExact(userID), "visitors")).
		All(ctx, runner)
}

func withEvents(ctx context.Context, client *ckom.Client, use func(context.Context, *ckom.Session) error) error {
	var cleanupErr error
	_, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (struct{}, error) {
		if err := session.CreateTemporaryTable(ctx, events); err != nil {
			return struct{}{}, err
		}
		if err := seedEvents(ctx, session); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, use(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	var result []pageStats
	err := withEvents(ctx, client, func(ctx context.Context, session *ckom.Session) (err error) {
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

func exampleSettings() ckom.Settings {
	return ckom.Settings{"async_insert": 0}
}

func statementLabel(req ckom.RecordedRequest) string {
	if req.Operation == "SELECT" {
		return "query_pageviews"
	}
	return strings.ToLower(req.Operation) + "_website_events"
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

	cfg := ckom.Config{Host: server.URL, DisableProxy: true, RequestTimeout: 30 * time.Second, Settings: exampleSettings()}
	transport, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		return payload, err
	}
	recorder := ckom.NewRecordingTransport(transport)
	cfg.Transport = recorder
	client, err := ckom.Open(cfg)
	if err != nil {
		return payload, errors.Join(err, recorder.Close())
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := run(ctx, client); err != nil {
		return payload, err
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for _, req := range recorder.Requests() {
		statement := captureStatement{
			Label: statementLabel(req), SQL: req.SQL, Format: req.Format,
			Params: map[string]string{}, Settings: map[string]string{},
		}
		maps.Copy(statement.Params, req.HTTPParams)
		for key, value := range req.Settings {
			statement.Settings[key] = fmt.Sprint(value)
		}
		if req.Body != "" {
			statement.SQL += "\n" + req.Body
		}
		payload.Statements = append(payload.Statements, statement)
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
	case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "), strings.HasPrefix(sql, "INSERT INTO "),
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
	client, err := ckom.Open(ckom.Config{
		Host: cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Auth: ckom.Auth{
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

func main() {
	captureJSON := flag.Bool("capture-json", false, "print recorded ClickHouse requests without a database")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var err error
	if *captureJSON {
		var payload capturePayload
		payload, err = capture(ctx)
		if err == nil {
			err = printJSON(os.Stdout, payload)
		}
	} else {
		err = connectAndRun(ctx)
	}
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
