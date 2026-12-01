package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cktype"
)

func TestGeneratorDrift(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	const checkedIn = "generated_schema_gen.go"
	generated := filepath.Join(t.TempDir(), checkedIn)
	for _, args := range [][]string{{"-out", generated}, {"-out", checkedIn, "-check"}} {
		// ckgen excludes its output from discovery, so also hide the program that consumes it.
		cmd := exec.CommandContext(ctx, "go", append([]string{"run", "../../cmd/ckgen", "-dir", ".", "-tags", "ckgen"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", cmd.Args, err, out)
		}
	}
	want, err := os.ReadFile(checkedIn)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(generated)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("generated_schema_gen.go differs from fresh ckgen output")
	}
}

func TestGeneratedBatchCheckpoint(t *testing.T) {
	recording := ckom.NewRecordingTransport(orderFixture{})
	client, err := ckom.Open(ckom.Config{Transport: recording})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	ctx := t.Context()
	batch, err := ckom.NewTypedBatch(ctx, client, orders)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := batch.Abort(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	inserter, err := NewOrdersBatchInserterFromBatch(batch)
	if err != nil {
		t.Fatal(err)
	}
	if err := inserter.Append(OrdersInsertRow{ID: 99}); err == nil || !strings.Contains(err.Error(), `column "quantity" is unset`) || inserter.Rows() != 0 {
		t.Fatalf("partial append error = %v, rows = %d", err, inserter.Rows())
	}
	want := expectedOrders()[0]
	if err := inserter.Append(OrdersInsertRow{ID: want.ID, Quantity: cktype.Some(want.Quantity),
		Amount: want.Amount, CreatedAt: want.CreatedAt, Channel: want.Channel}); err != nil {
		t.Fatal(err)
	}
	if inserter.Rows() != 1 {
		t.Fatalf("rows after valid append = %d, want 1", inserter.Rows())
	}
	if err := inserter.Send(ctx); err != nil {
		t.Fatal(err)
	}
	if err := insertOrder(ctx, client, OrdersInsertRow{ID: want.ID, Amount: want.Amount, CreatedAt: want.CreatedAt, Channel: want.Channel},
		orderID, amount, createdAt, channel); err != nil {
		t.Fatal(err)
	}
	requests := recording.Requests()
	if len(requests) != 2 || requests[0].Body == "" || requests[1].Body == "" || requests[1].Format != "Native" ||
		requests[1].SQL != "INSERT INTO `ckom_example_codegen_orders` (`id`, `amount`, `created_at`, `channel`)" {
		t.Fatalf("unexpected generated batch requests: %+v", requests)
	}
}

func TestCodegenCapture(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stmts := payload.Statements
	if payload.Transport != "http" || len(stmts) != 7 {
		t.Fatalf("unexpected capture: %+v", payload)
	}
	ddl, err := ckom.CompileCreateTable(orders)
	if err != nil {
		t.Fatal(err)
	}
	if stmts[0].SQL != ddl.Statement || !strings.Contains(ddl.Statement, "`quantity` UInt32 DEFAULT 2") ||
		!strings.Contains(ddl.Statement, "`channel_upper` String MATERIALIZED upper(`channel`)") {
		t.Fatalf("unexpected DDL: %s", stmts[0].SQL)
	}
	if stmts[2].SQL != "INSERT INTO `ckom_example_codegen_orders` (`id`, `amount`, `created_at`, `channel`) FORMAT Native" ||
		stmts[3].SQL != "INSERT INTO `ckom_example_codegen_orders` (`id`, `quantity`, `amount`, `created_at`, `channel`) FORMAT Native" {
		t.Fatalf("unexpected batch headers: %q / %q", stmts[2].SQL, stmts[3].SQL)
	}
	if stmts[4].SQL != stmts[5].SQL || !strings.Contains(stmts[4].SQL, "AS `ID`") || stmts[4].Format != "JSON" ||
		stmts[4].Settings["output_format_json_quote_decimals"] != "1" || stmts[1].Params["orm_param1"] != orders.Name() {
		t.Fatalf("unexpected binder or scan: %+v / %+v", stmts[4], stmts[5])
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
		if payload.Name != "codegen-typed-batch" || len(payload.Statements) == 0 {
			t.Fatalf("unexpected capture payload: %+v", payload)
		}
		previous = out
	}
}
