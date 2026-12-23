package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/ckexec/ckhttp"
)

func mockClickHouse(t *testing.T, node string, status int, hits *atomic.Int32) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if status != http.StatusOK {
			http.Error(w, "service unavailable", status)
			return
		}
		if r.URL.Path == "/ping" {
			_, _ = fmt.Fprintln(w, "Ok.")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"meta":[{"name":"ready","type":"UInt8"},{"name":"node","type":"String"},{"name":"database","type":"String"}],"data":[{"ready":1,"node":%q,"database":"default"}],"rows":1}`, node)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func testClient(t *testing.T, cfg ckhttp.Config) *ckhttp.Client {
	t.Helper()
	client, err := ckhttp.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}

func TestFailoverClosedEndpoint(t *testing.T) {
	bad := httptest.NewServer(http.NotFoundHandler())
	bad.Close()
	var hits atomic.Int32
	good := mockClickHouse(t, "healthy", http.StatusOK, &hits)
	cfg := poolConfig(ckhttp.Config{Endpoints: []string{bad.URL, good}, DisableProxy: true}, ckhttp.FailoverInOrder)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := testClient(t, cfg)
	if err := client.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := queryNode(ctx, client)
	if err != nil || got != (nodeResult{1, "healthy", "default"}) || hits.Load() != 2 {
		t.Fatalf("automatic failover got %+v, hits=%d, err=%v", got, hits.Load(), err)
	}
}

func TestRejectedEndpointAndHealthProbe(t *testing.T) {
	var rejected, healthy atomic.Int32
	bad := mockClickHouse(t, "", http.StatusServiceUnavailable, &rejected)
	good := mockClickHouse(t, "healthy", http.StatusOK, &healthy)
	cfg := poolConfig(ckhttp.Config{Endpoints: []string{bad, good}, DisableProxy: true}, ckhttp.FailoverInOrder)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, err := queryNode(ctx, testClient(t, cfg))
	if detail, ok := ckexec.AsClickHouseError(err); !ok || detail.HTTPStatus != http.StatusServiceUnavailable ||
		detail.ExecutionState != ckexec.ExecutionStateRejected || rejected.Load() != 1 || healthy.Load() != 0 {
		t.Fatalf("query error=%v, rejected hits=%d, healthy hits=%d", err, rejected.Load(), healthy.Load())
	}

	routed, err := selectHealthyClient(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := routed.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := run(ctx, routed); err != nil {
		t.Fatal(err)
	}
	if rejected.Load() != 2 || healthy.Load() != 2 {
		t.Fatalf("after routing: rejected hits=%d, healthy hits=%d", rejected.Load(), healthy.Load())
	}
}

func TestRoundRobin(t *testing.T) {
	var one, two atomic.Int32
	first := mockClickHouse(t, "first", http.StatusOK, &one)
	second := mockClickHouse(t, "second", http.StatusOK, &two)
	cfg := poolConfig(ckhttp.Config{Endpoints: []string{first, second}, DisableProxy: true}, ckhttp.FailoverRoundRobin)
	client := testClient(t, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, want := range []string{"first", "second", "first", "second"} {
		node, err := queryNode(ctx, client)
		if err != nil || node.Node != want {
			t.Fatalf("round robin returned %+v, want %q (error %v)", node, want, err)
		}
	}
	if one.Load() != 2 || two.Load() != 2 {
		t.Fatalf("request counts: first=%d, second=%d", one.Load(), two.Load())
	}
}

func TestPoolCapture(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if payload.Transport != "http" || len(payload.Statements) != 1 ||
		payload.Statements[0].SQL != nodeSQL || payload.Statements[0].Format != "JSON" ||
		payload.Statements[0].Settings["wait_end_of_query"] != "1" {
		t.Fatalf("unexpected capture: %+v", payload)
	}
}

func TestCaptureJSON(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var previous []byte
	for range 2 {
		out, err := exec.CommandContext(ctx, "go", "run", ".", "-capture-json").Output()
		if err != nil {
			if e, ok := errors.AsType[*exec.ExitError](err); ok {
				t.Fatalf("capture command: %v\n%s", e, e.Stderr)
			}
			t.Fatal(err)
		}
		if previous != nil && !bytes.Equal(previous, out) {
			t.Fatalf("capture JSON changed between runs:\n%s\n%s", previous, out)
		}
		if !bytes.HasPrefix(out, []byte("{\n  \"name\"")) || bytes.Contains(out, []byte(": null")) {
			t.Fatalf("expected indented JSON with object maps: %s", out)
		}
		var payload capturePayload
		if err := json.Unmarshal(out, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Name != "pool-failover" || len(payload.Statements) == 0 {
			t.Fatalf("unexpected capture payload: %+v", payload)
		}
		previous = out
	}
}
