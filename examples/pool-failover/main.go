// HTTP failover retries unsent requests. Health probes route around a rejected endpoint.
package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/cksql"
)

const nodeSQL = "SELECT toUInt8(1) AS ready, hostName() AS node, currentDatabase() AS database"

func poolConfig(cfg ckhttp.Config, strategy ckhttp.FailoverStrategy) ckhttp.Config {
	cfg.Failover = strategy
	cfg.DefaultFormat = "JSON"
	cfg.MaxIdleConns = 2
	cfg.MaxIdleConnsPerHost = 2
	cfg.MaxConnsPerHost = 4
	cfg.DialTimeout = 2 * time.Second
	return cfg
}

func closedEndpoint() (string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	return "http://" + listener.Addr().String(), listener.Close()
}

func selectHealthyClient(ctx context.Context, cfg ckhttp.Config) (*ckhttp.Client, error) {
	failures := []error{errors.New("no healthy ClickHouse endpoint")}
	for _, endpoint := range cfg.Endpoints {
		candidate := cfg
		candidate.Endpoints = []string{endpoint}
		client, err := ckhttp.Open(candidate)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = client.Ping(probe)
		cancel()
		if err == nil {
			return client, nil
		}
		failures = append(failures, err, client.Close())
	}
	return nil, errors.Join(failures...)
}

type nodeResult struct {
	Ready    uint8  `db:"ready" json:"ready"`
	Node     string `db:"node" json:"node"`
	Database string `db:"database" json:"database"`
}

func queryNode(ctx context.Context, exec ckexec.Executor) (nodeResult, error) {
	plan, err := cksql.SQL(nodeSQL).ToSQL()
	if err != nil {
		return nodeResult{}, err
	}
	res, err := ckexec.ScanPlanStructs[nodeResult](ctx, exec, plan)
	if err != nil {
		return nodeResult{}, err
	}
	if len(res.Rows) == 0 {
		return nodeResult{}, ckexec.ErrNoRows
	}
	if len(res.Rows) > 1 {
		return nodeResult{}, ckexec.ErrMultipleRows
	}
	result := res.Rows[0]
	if result.Ready != 1 || result.Node == "" || result.Database == "" {
		return nodeResult{}, fmt.Errorf("unexpected node response: %+v", result)
	}
	return result, nil
}

func run(ctx context.Context, exec ckexec.Executor) error {
	_, err := queryNode(ctx, exec)
	return err
}

func demonstrate(ctx context.Context, cfg ckhttp.Config) (nodeResult, error) {
	badURL, err := closedEndpoint()
	if err != nil {
		return nodeResult{}, err
	}
	automatic := cfg
	automatic.Endpoints = append([]string{badURL}, cfg.Endpoints...)
	client, err := ckhttp.Open(automatic)
	if err != nil {
		return nodeResult{}, err
	}
	if err := client.Ping(ctx); err != nil {
		return nodeResult{}, fmt.Errorf("automatic failover ping: %w", errors.Join(err, client.Close()))
	}
	result, err := queryNode(ctx, client)
	if err := errors.Join(err, client.Close()); err != nil {
		return nodeResult{}, fmt.Errorf("automatic failover query: %w", err)
	}

	unavailable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
	}))
	defer unavailable.Close()
	cfg.Endpoints = append([]string{unavailable.URL}, cfg.Endpoints...)
	healthy, err := selectHealthyClient(ctx, cfg)
	if err != nil {
		return nodeResult{}, err
	}
	return result, errors.Join(run(ctx, healthy), healthy.Close())
}

func main() {
	captureJSON := flag.Bool("capture-json", false, "print deterministic SQL capture without a server")
	flag.Parse()
	if err := execute(*captureJSON); err != nil {
		log.Fatal(err)
	}
}

func execute(captureJSON bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			return err
		}
		return printJSON(payload)
	}
	cfg := poolConfig(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	}, ckhttp.FailoverInOrder)
	result, err := demonstrate(ctx, cfg)
	if err != nil {
		return err
	}
	return printJSON(map[string]any{"automatic_failover": result, "health_probe_routing": true})
}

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

func printJSON(value any) error {
	data, err := json.Marshal(value, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}

func capture(ctx context.Context) (capturePayload, error) {
	payload := capturePayload{
		Name:      "pool-failover",
		Title:     "Pooled HTTP requests and endpoint failover",
		Transport: "http",
	}
	var (
		mu         sync.Mutex
		statements []captureStatement
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()
		sql := queryParams.Get("query")
		if sql == "" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			sql = string(body)
		}
		format := cmp.Or(queryParams.Get("default_format"), "JSON")
		if trimmed, ok := strings.CutSuffix(sql, "\nFORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		} else if trimmed, ok := strings.CutSuffix(sql, " FORMAT JSON"); ok {
			sql = trimmed
			format = "JSON"
		}
		settings := map[string]string{}
		for key, values := range queryParams {
			if len(values) == 0 {
				continue
			}
			switch key {
			case "query", "query_id", "session_id", "session_check", "session_timeout", "database", "default_format":
			default:
				settings[key] = values[0]
			}
		}
		mu.Lock()
		statements = append(statements, captureStatement{
			Label:    "read the healthy node",
			SQL:      sql,
			Params:   map[string]string{},
			Settings: settings,
			Format:   format,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":[{"name":"ready","type":"UInt8"},{"name":"node","type":"String"},{"name":"database","type":"String"}],"data":[{"ready":1,"node":"fixture","database":"default"}],"rows":1}`)
	}))
	defer server.Close()

	cfg := poolConfig(ckhttp.Config{Endpoints: []string{server.URL}, DisableProxy: true}, ckhttp.FailoverInOrder)
	client, err := ckhttp.Open(cfg)
	if err != nil {
		return payload, err
	}
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return payload, err
	}
	if len(statements) != 1 {
		return payload, fmt.Errorf("captured %d requests, want 1", len(statements))
	}
	payload.Statements = statements
	return payload, nil
}
