package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ecospec/go-ckom/ckexec/ckhttp"
	"github.com/ecospec/go-ckom/ckexec/ckotel"
)

func TestCapture(t *testing.T) {
	var output [2]bytes.Buffer
	var payload capturePayload
	for i := range output {
		var err error
		payload, err = capture(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if err := writeJSON(&output[i], payload); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(output[0].Bytes(), output[1].Bytes()) {
		t.Fatal("capture JSON changed between runs")
	}
	if payload.Name != name || payload.Title == "" || payload.Transport != "http" || len(payload.Statements) != 4 {
		t.Fatalf("capture metadata or statement count = %+v", payload)
	}
	for _, statement := range payload.Statements {
		if statement.Label == "" || statement.SQL == "" || statement.Params == nil || statement.Settings == nil {
			t.Fatalf("incomplete statement: %+v", statement)
		}
	}
	if !strings.Contains(output[0].String(), `"params": {}`) || strings.Contains(output[0].String(), `"settings": null`) {
		t.Fatalf("capture did not encode maps as objects: %s", &output[0])
	}
	s := payload.Statements
	requireSQL(t, s[0].SQL, "CREATE TEMPORARY TABLE `readings`", "`probe_id` String", "`signal` Float64", "ENGINE = Memory")
	requireSQL(t, s[1].SQL, "INSERT INTO `readings` (`probe_id`, `signal`) VALUES")
	requireSQL(t, s[2].SQL, "avg(`readings`.`signal`) AS `average`", "GROUP BY `readings`.`probe_id`", "ORDER BY `readings`.`probe_id` ASC")
	if s[1].Settings["async_insert"] != "0" || s[2].Format != "JSON" || s[3].SQL != "DROP TEMPORARY TABLE IF EXISTS `readings`" {
		t.Errorf("unexpected capture statements: %+v", s)
	}
	for _, stmt := range s {
		if len(stmt.Params) != 0 {
			t.Errorf("unexpected SQL parameters: %v", stmt.Params)
		}
	}
}

func requireSQL(t *testing.T, sql string, clauses ...string) {
	t.Helper()
	for _, clause := range clauses {
		if !strings.Contains(sql, clause) {
			t.Errorf("SQL missing %q:\n%s", clause, sql)
		}
	}
}

func Example() {
	payload, err := capture(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(payload.Statements[0].Label)
	// Output: create readings
}

func openClient(t *testing.T, cfg ckhttp.Config) *ckhttp.Client {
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func fakeHTTP(t *testing.T, cfg ckhttp.Config, fail bool, observe func(*http.Request)) *ckhttp.Client {
	t.Helper()
	const rows = `{"meta":[{"name":"probe_id","type":"String"},{"name":"average","type":"Float64"}],"data":[{"probe_id":"alpha","average":2},{"probe_id":"beta","average":4}],"rows":2}`
	var requests int
	cfg.Endpoints = []string{"http://clickhouse.test"}
	cfg.DefaultFormat = "JSON"
	cfg.RoundTripper = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		defer func() {
			if err := req.Body.Close(); err != nil {
				t.Error(err)
			}
		}()
		if _, err := io.Copy(io.Discard, req.Body); err != nil {
			return nil, err
		}
		observe(req)
		requests++
		body, code := "", http.StatusOK
		if requests == 3 {
			body = rows
			if fail {
				body, code = "query failed", http.StatusInternalServerError
			}
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return openClient(t, cfg)
}

func TestRunTracing(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail_select=%t", fail), func(t *testing.T) {
			var cfg ckhttp.Config
			ctx, exp, err := setupTracing(t.Context(), &cfg)
			if err != nil {
				t.Fatal(err)
			}
			var headers []string
			client := fakeHTTP(t, cfg, fail, func(req *http.Request) {
				headers = append(headers, req.Header.Get("traceparent"))
			})
			if err := run(ctx, client); (err != nil) != fail {
				t.Fatalf("run returned %v, fail_select=%t", err, fail)
			}
			assertTracing(t, exp, headers, fail)
		})
	}
}

func assertTracing(t *testing.T, exp *exporter, headers []string, fail bool) {
	t.Helper()
	names := []string{"clickhouse CREATE", "clickhouse INSERT", "clickhouse SELECT", "clickhouse DROP"}
	operations := []string{"CREATE", "INSERT", "SELECT", "DROP"}
	if len(exp.spans) != len(names) || len(exp.metrics) != len(names) || len(headers) != len(names) {
		t.Fatalf("got %d spans, %d metrics, %d headers, want four of each", len(exp.spans), len(exp.metrics), len(headers))
	}
	seen := map[[8]byte]bool{exp.parent.SpanID: true}
	for i, span := range exp.spans {
		status := ckotel.StatusOK
		if fail && i == 2 {
			status = ckotel.StatusError
		}
		if span.Name != names[i] || span.Status != status.String() || span.Parent != reportTraceparent {
			t.Errorf("span %d = %+v", i, span)
		}
		if span.Attributes[ckotel.AttrDBSystemName] != "clickhouse" {
			t.Errorf("span %d missing db.system.name: %v", i, span.Attributes)
		}
		for _, key := range []string{"db.statement", "db.query.text"} {
			if _, ok := span.Attributes[key]; ok {
				t.Errorf("span %d includes %s", i, key)
			}
		}
		wire, err := ckotel.ParseTraceparent(headers[i])
		if err != nil || headers[i] != span.Traceparent || wire.TraceID != exp.parent.TraceID || !wire.IsSampled() || seen[wire.SpanID] {
			t.Errorf("invalid or mismatched traceparent %q for span %d: %v", headers[i], i, err)
		}
		seen[wire.SpanID] = true
		metric := exp.metrics[i]
		if metric.Operation != operations[i] || metric.Status != status {
			t.Errorf("metric %d = %+v", i, metric)
		}
	}
	slogOut := exp.slogBuf.String()
	logLines := strings.Split(strings.TrimSpace(slogOut), "\n")
	if len(logLines) != len(names)*2 {
		t.Fatalf("slog lines = %d, want %d:\n%s", len(logLines), len(names)*2, slogOut)
	}
	if !strings.Contains(slogOut, `"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"`) || !strings.Contains(slogOut, `"span_id"`) {
		t.Errorf("slog output missing trace_id/span_id correlation:\n%s", slogOut)
	}
	if strings.Contains(slogOut, "avg(") {
		t.Errorf("slog output unexpectedly leaked raw SQL:\n%s", slogOut)
	}
}
