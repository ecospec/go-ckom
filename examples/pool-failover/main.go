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
	"time"

	"github.com/MunMunMiao/go-ckom"
)

const nodeSQL = "SELECT toUInt8(1) AS ready, hostName() AS node, currentDatabase() AS database"

func poolConfig(cfg ckom.Config, strategy ckom.FailoverStrategy) ckom.Config {
	ckom.WithFailover(strategy)(&cfg)
	ckom.WithPool(ckom.PoolConfig{
		MaxOpenConns: 4, MaxIdleConns: 2, MaxConnsPerHost: 4, MaxIdleConnsPerHost: 2,
		DialTimeout: 2 * time.Second,
	})(&cfg)
	return cfg
}

func closedEndpoint() (string, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	return "http://" + listener.Addr().String(), listener.Close()
}

func selectHealthyClient(ctx context.Context, cfg ckom.Config) (*ckom.Client, error) {
	failures := []error{errors.New("no healthy ClickHouse endpoint")}
	for _, endpoint := range cfg.Endpoints {
		candidate := cfg
		candidate.Endpoints = []string{endpoint}
		client, err := ckom.Open(candidate)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = client.HealthCheck(probe)
		cancel()
		if err == nil {
			return client, nil
		}
		failures = append(failures, err, client.Close())
	}
	return nil, errors.Join(failures...)
}

type nodeResult struct {
	Ready    uint8  `json:"ready"`
	Node     string `json:"node"`
	Database string `json:"database"`
}

func queryNode(ctx context.Context, client *ckom.Client) (result nodeResult, err error) {
	rows, err := client.RawQuery(ctx, nodeSQL)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if !rows.Next() {
		return result, cmp.Or(rows.Err(), ckom.ErrNoRows)
	}
	if err := rows.ScanRow(&result.Ready, &result.Node, &result.Database); err != nil {
		return result, err
	}
	if rows.Next() {
		return result, ckom.ErrMultipleRows
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	if result.Ready != 1 || result.Node == "" || result.Database == "" {
		return result, fmt.Errorf("unexpected node response: %+v", result)
	}
	return result, nil
}

func run(ctx context.Context, client *ckom.Client) error {
	_, err := queryNode(ctx, client)
	return err
}

func demonstrate(ctx context.Context, cfg ckom.Config) (nodeResult, error) {
	badURL, err := closedEndpoint()
	if err != nil {
		return nodeResult{}, err
	}
	automatic := cfg
	automatic.Endpoints = append([]string{badURL}, cfg.Endpoints...)
	client, err := ckom.Open(automatic)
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if *captureJSON {
		payload, err := capture(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if err := printJSON(payload); err != nil {
			log.Fatal(err)
		}
		return
	}
	cfg := poolConfig(ckom.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckom.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	}, ckom.FailoverInOrder)
	result, err := demonstrate(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	if err := printJSON(map[string]any{"automatic_failover": result, "health_probe_routing": true}); err != nil {
		log.Fatal(err)
	}
}

type capturePayload struct {
	Name       string             `json:"name"`
	Title      string             `json:"title"`
	Transport  string             `json:"transport"`
	Statements []captureStatement `json:"statements"`
}

type captureStatement struct {
	Label    string         `json:"label"`
	SQL      string         `json:"sql"`
	Params   map[string]any `json:"params"`
	Settings ckom.Settings  `json:"settings"`
	Format   string         `json:"format"`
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
	payload := capturePayload{Name: "pool-failover", Title: "Pooled HTTP requests and endpoint failover", Transport: "http"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":[{"name":"ready","type":"UInt8"},{"name":"node","type":"String"},{"name":"database","type":"String"}],"data":[{"ready":1,"node":"fixture","database":"default"}],"rows":1}`)
	}))
	defer server.Close()
	cfg := poolConfig(ckom.Config{Endpoints: []string{server.URL}, DisableProxy: true}, ckom.FailoverInOrder)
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
	if err := errors.Join(run(ctx, client), client.Close()); err != nil {
		return payload, err
	}
	requests := recording.Requests()
	if len(requests) != 1 {
		return payload, fmt.Errorf("captured %d requests, want 1", len(requests))
	}
	req := requests[0]
	payload.Statements = []captureStatement{{"read the healthy node", req.SQL, req.Params, req.Settings, req.Format}}
	return payload, nil
}
