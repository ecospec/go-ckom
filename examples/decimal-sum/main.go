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
	name  = "decimal-sum"
	title = "Exact Decimal totals"
)

const selectResponse = `{
	"meta":[{"name":"probe_id","type":"String"},{"name":"total","type":"Decimal(38, 5)"},{"name":"total_type","type":"String"}],
	"data":[{"probe_id":"alpha","total":"3.30003","total_type":"Decimal(38, 5)"}],
	"rows":1
}`

type probeTotal struct {
	ProbeID   string         `json:"probe_id"`
	Total     cktype.Decimal `json:"total"`
	TotalType string         `json:"total_type"`
}

func queryTotals(ctx context.Context, client *ckom.Client) ([]probeTotal, error) {
	builder := ckom.NewTableBuilder("probes", ckom.NewMemory())
	probeID := ckom.AddColumn(builder, ckom.Column("probe_id", ckom.String()))
	signal := ckom.AddColumn(builder, ckom.Column("signal", ckom.Decimal(20, 5)))
	status := ckom.AddColumn(builder, ckom.Column("status", ckom.Int16()))
	probes := builder.Build(ckom.TableOptions{Temporary: true})

	var cleanupErr error
	rows, err := ckom.RunInSession(ctx, client, func(ctx context.Context, session *ckom.Session) ([]probeTotal, error) {
		if err := session.CreateTemporaryTable(ctx, probes); err != nil {
			return nil, err
		}
		insert := ckom.Insert(probes)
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
			insert = insert.Values(ckom.Value(probeID, row.probeID), ckom.Value(signal, value), ckom.Value(status, row.status))
		}
		if err := insert.Exec(ctx, session); err != nil {
			return nil, err
		}

		total := fn.SumDecimal(signal)
		totalType := ckom.TypedFuncExpr[string]("toTypeName", ckom.String().TypeInfo(), total)
		return ckom.From(probes).Where(ckom.Eq(status, 1)).GroupBy(probeID).
			OrderBy(ckom.Desc(total), ckom.Asc(probeID)).Limit(20).
			SelectRow(func(bind *ckom.RowBinder, row *probeTotal) {
				bind.Bind(probeID, &row.ProbeID)
				bind.Bind(ckom.As(total, "total"), &row.Total)
				bind.Bind(ckom.As(totalType, "total_type"), &row.TotalType)
			}).All(ctx, session)
	}, ckom.WithSessionOnCleanupError(func(errs []error, _ string) { cleanupErr = errors.Join(errs...) }))
	return rows, errors.Join(err, cleanupErr)
}

func run(ctx context.Context, client *ckom.Client) error {
	rows, err := queryTotals(ctx, client)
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

func capture(ctx context.Context) (_ capturePayload, err error) {
	server := httptest.NewServer(http.HandlerFunc(serveCapture))
	defer server.Close()

	cfg := ckom.Config{
		Protocol: ckom.ProtocolHTTP, Host: server.URL, DisableProxy: true,
		RequestTimeout: 30 * time.Second, Settings: ckom.Settings{"async_insert": 0},
	}
	transport, err := ckom.NewHTTPTransport(cfg)
	if err != nil {
		return capturePayload{}, err
	}
	recorder := ckom.NewRecordingTransport(transport)
	cfg.Transport = recorder
	client, err := ckom.Open(cfg)
	if err != nil {
		return capturePayload{}, errors.Join(err, recorder.Close())
	}
	defer func() { err = errors.Join(err, client.Close()) }()

	if err := run(ctx, client); err != nil {
		return capturePayload{}, err
	}
	requests := recorder.Requests()
	payload := capturePayload{Name: name, Title: title, Transport: "http", Statements: make([]capturedStatement, 0, len(requests))}
	for _, req := range requests {
		label := strings.ToLower(req.Operation)
		if req.Table != "" {
			label += " " + req.Table
		}
		sql := req.SQL
		if req.Body != "" {
			sql += "\n" + req.Body
		}
		params := req.HTTPParams
		if params == nil {
			params = map[string]string{}
		}
		settings := make(map[string]string, len(req.Settings))
		for key, value := range req.Settings {
			settings[key] = fmt.Sprint(value)
		}
		payload.Statements = append(payload.Statements, capturedStatement{
			Label: label, SQL: sql, Params: params, Settings: settings, Format: req.Format,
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
		strings.HasPrefix(sql, "INSERT INTO "), strings.HasPrefix(sql, "DROP TEMPORARY TABLE "):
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
	client, err := ckom.Open(ckom.Config{
		Protocol: ckom.ProtocolHTTP,
		Host:     cmp.Or(os.Getenv("CKOM_URL"), "http://127.0.0.1:8123"),
		Database: cmp.Or(os.Getenv("CKOM_DATABASE"), "default"),
		Auth: ckom.Auth{
			Username: cmp.Or(os.Getenv("CKOM_USER"), "default"),
			Password: os.Getenv("CKOM_PASSWORD"),
		},
		RequestTimeout: 30 * time.Second,
		Settings:       ckom.Settings{"async_insert": 0},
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
