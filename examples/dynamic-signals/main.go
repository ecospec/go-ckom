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

const exampleName = "dynamic-signals"
const exampleTitle = "Filtering Map signals"

type signalScore struct {
	InteractionID string  `db:"interaction_id" json:"interactionId"`
	Score         float64 `db:"score" json:"score"`
}

func matchingSignals(ctx context.Context, client *ckom.Client, signal string, threshold float64) ([]signalScore, error) {
	b := ckom.NewTableBuilder("interactions", ckom.NewMemory())
	id := ckom.AddColumn(b, ckom.Column("interaction_id", ckom.String()))
	signals := ckom.AddColumn(b, ckom.Column("signals", ckom.Map(ckom.String(), ckom.Float64())))
	interactions := b.Build()

	var cleanupErr error
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]signalScore, error) {
		if err := session.CreateTemporaryTable(ctx, interactions); err != nil {
			return nil, err
		}
		type entry = cktype.MapEntry[string, float64]
		insert := ckom.Insert(interactions)
		for _, row := range []struct {
			id      string
			signals []entry
		}{
			{"above", []entry{{Key: "new_model", Value: 0.9}, {Key: "legacy_model", Value: 0.2}}},
			{"boundary", []entry{{Key: "new_model", Value: 0.8}}},
			{"below", []entry{{Key: "new_model", Value: 0.79}}},
			{"zero", []entry{{Key: "new_model", Value: 0}}},
			{"missing", []entry{{Key: "legacy_model", Value: 0.99}}},
			{"empty", []entry{}},
		} {
			insert = insert.Values(ckom.Value(id, row.id), ckom.Value(signals, row.signals))
		}
		if err := insert.Exec(ctx, session); err != nil {
			return nil, fmt.Errorf("seed interactions: %w", err)
		}

		key := ckom.Param(ckom.String(), signal)
		score := ckom.TypedFuncExpr[float64]("arrayElement", ckom.Float64().TypeInfo(), signals, key)
		// A missing key also reads as zero in ClickHouse.
		return ckom.From(interactions).Where(fn.MapContains(signals, key), ckom.Gte(score, threshold)).
			OrderBy(ckom.Asc(id)).ScanStructs[signalScore](id, ckom.As(score, "score")).All(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	rows, err := matchingSignals(ctx, client, "new_model", 0.8)
	if err != nil || len(rows) == 0 {
		return err
	}
	return printJSON(rows)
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
	labels := []string{"create interactions", "insert interactions", "filter model signals", "drop interactions"}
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
			return `{"meta":[{"name":"interaction_id","type":"String"},{"name":"score","type":"Float64"}],"data":[],"rows":0}`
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
	return ckom.Settings{"async_insert": 0}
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
