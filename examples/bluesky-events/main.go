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

const exampleName = "bluesky-events"
const exampleTitle = "Querying JSON event payloads"

type collectionCount struct {
	Collection string `db:"collection" json:"collection"`
	Events     uint64 `db:"events" json:"events"`
	Users      uint64 `db:"users" json:"users"`
}

type post struct {
	DID    string         `db:"did" json:"did"`
	TimeUS uint64         `db:"time_us" json:"timeUs,string"`
	Text   string         `db:"text" json:"text"`
	Commit cktype.JSONDoc `db:"commit" json:"commit"`
}

type eventSummary struct {
	ByCollection []collectionCount `json:"byCollection"`
	Posts        []post            `json:"posts"`
}

func summarizeEvents(ctx context.Context, client *ckom.Client) (eventSummary, error) {
	const postCollection = "app.bsky.feed.post"
	const likeCollection = "app.bsky.feed.like"
	b := ckom.NewTableBuilder("bluesky", ckom.NewMemory())
	lowCardinality := ckom.LowCardinality(ckom.String())
	data := ckom.AddColumn(b, ckom.Column("data", ckom.JSON(
		ckom.JSONHintPath("commit.collection", lowCardinality),
		ckom.JSONHintPath("commit.operation", lowCardinality),
		ckom.JSONHintPath("did", ckom.String()),
		ckom.JSONHintPath("kind", lowCardinality),
		ckom.JSONHintPath("time_us", ckom.UInt64()),
	)))
	bluesky := b.Build()

	var cleanupErr error
	summary, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) (eventSummary, error) {
		if err := session.CreateTemporaryTable(ctx, bluesky); err != nil {
			return eventSummary{}, err
		}
		insert := ckom.Insert(bluesky)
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
			insert = insert.Values(ckom.Value(data, doc))
		}
		if err := insert.Exec(ctx, session); err != nil {
			return eventSummary{}, fmt.Errorf("seed Bluesky events: %w", err)
		}

		collection := ckom.JSONPathExpr[string](data, "commit.collection")
		kind := ckom.JSONPathExpr[string](data, "kind")
		operation := ckom.JSONPathExpr[string](data, "commit.operation")
		did := ckom.JSONPathExpr[string](data, "did")
		timeUS := ckom.JSONPathExpr[uint64](data, "time_us")
		created := ckom.From(bluesky).Where(ckom.Eq(kind, "commit"), ckom.Eq(operation, "create"))

		count := fn.Count()
		byCollection, err := created.GroupBy(collection).OrderBy(ckom.Desc(count), ckom.Asc(collection)).
			ScanStructs[collectionCount](ckom.As(collection, "collection"), ckom.As(count, "events"),
			ckom.As(fn.UniqExact(did), "users")).All(ctx, session)
		if err != nil {
			return eventSummary{}, err
		}

		text := ckom.JSONDynamicCastExpr(data, "commit.record.text", ckom.String())
		commit := ckom.JSONSubobjectExpr(data, "commit")
		posts, err := created.Where(ckom.Eq(collection, postCollection)).OrderBy(ckom.Asc(timeUS)).
			ScanStructs[post](ckom.As(did, "did"), ckom.As(timeUS, "time_us"),
			ckom.As(text, "text"), ckom.As(commit, "commit")).All(ctx, session)
		return eventSummary{ByCollection: byCollection, Posts: posts}, err
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return summary, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	summary, err := summarizeEvents(ctx, client)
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

func capture(ctx context.Context) (payload capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
	defer server.Close()

	cfg := ckom.Config{Host: server.URL, DisableProxy: true, RequestTimeout: 30 * time.Second, Settings: exampleSettings()}
	transport, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		return payload, err
	}
	recording := ckom.NewRecordingTransport(transport)
	cfg.Transport = recording
	client, err := ckom.Open(cfg)
	if err != nil {
		return payload, errors.Join(err, recording.Close())
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := run(ctx, client); err != nil {
		return payload, err
	}
	labels := []string{"create bluesky", "insert events", "count created events by collection", "read posts", "drop bluesky"}
	requests := recording.Requests()
	if len(requests) != len(labels) {
		return payload, fmt.Errorf("captured %d statements, want %d", len(requests), len(labels))
	}
	payload = capturePayload{Name: exampleName, Title: exampleTitle, Transport: "http"}
	for i, req := range requests {
		statement := capturedStatement{Label: labels[i], SQL: req.SQL, Format: req.Format,
			Params: map[string]string{}, Settings: make(map[string]string, len(req.Settings))}
		if req.Body != "" {
			statement.SQL += "\n" + req.Body
		}
		maps.Copy(statement.Params, req.HTTPParams)
		for key, value := range req.Settings {
			statement.Settings[key] = fmt.Sprint(value)
		}
		payload.Statements = append(payload.Statements, statement)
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

	reply := func() string {
		switch {
		case strings.HasPrefix(sql, "SELECT ") && strings.HasSuffix(sql, "\nFORMAT JSON"):
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(sql, " GROUP BY ") {
				return `{"meta":[{"name":"collection","type":"LowCardinality(String)"},{"name":"events","type":"UInt64"},{"name":"users","type":"UInt64"}],"data":[],"rows":0}`
			}
			return `{"meta":[{"name":"did","type":"String"},{"name":"time_us","type":"UInt64"},{"name":"text","type":"Nullable(String)"},{"name":"commit","type":"JSON"}],"data":[],"rows":0}`
		case strings.HasPrefix(sql, "CREATE TEMPORARY TABLE "),
			strings.HasPrefix(sql, "INSERT INTO "),
			strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
			return "Ok.\n"
		default:
			return ""
		}
	}()
	if reply == "" {
		http.Error(w, fmt.Sprintf("unexpected ClickHouse statement: %q", sql), http.StatusBadRequest)
		return
	}
	if _, err := io.WriteString(w, reply); err != nil {
		log.Printf("write capture response: %v", err)
	}
}

func exampleSettings() ckom.Settings {
	return ckom.Settings{"async_insert": 0, "enable_json_type": 1, "allow_experimental_json_type": 1}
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
	client, err := ckom.Open(ckom.Config{
		Host:     cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Database: cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckom.Auth{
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
