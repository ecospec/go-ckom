// HTTP failover retries unsent requests. Health probes route around a rejected endpoint.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	return "http://" + ln.Addr().String(), ln.Close()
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
	if len(res.Rows) != 1 || res.Rows[0].Ready != 1 || res.Rows[0].Node == "" || res.Rows[0].Database == "" {
		return nodeResult{}, fmt.Errorf("unexpected node response: %+v", res.Rows)
	}
	return res.Rows[0], nil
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
	_, qErr := queryNode(ctx, healthy)
	return result, errors.Join(qErr, healthy.Close())
}

func main() {
	if err := runMain(); err != nil {
		log.Fatal(err)
	}
}

func runMain() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := poolConfig(ckhttp.Config{
		Endpoints: []string{cmp.Or(os.Getenv("CKOM_URL"), "http://localhost:8123")},
		Database:  os.Getenv("CKOM_DATABASE"),
		Auth:      ckhttp.Auth{Username: os.Getenv("CKOM_USER"), Password: os.Getenv("CKOM_PASSWORD")},
	}, ckhttp.FailoverInOrder)
	result, err := demonstrate(ctx, cfg)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"automatic_failover": result, "health_probe_routing": true})
}
