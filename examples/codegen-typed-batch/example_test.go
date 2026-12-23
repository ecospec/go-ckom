package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
	"github.com/ecospec/go-ckom/cktype"
	"github.com/ecospec/go-ckom/query"
)

func TestTypedBatchValidation(t *testing.T) {
	ctx := t.Context()
	drv := &recordingOrderDriver{}

	spec, err := query.InsertInto(orders).BatchSpec()
	if err != nil {
		t.Fatal(err)
	}
	block, err := ckexec.NewInsertBlock(ctx, drv, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := block.Close(); err != nil {
			t.Error(err)
		}
	})
	inserter, err := NewOrdersBatchInserterFromBlock(block, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := inserter.Append(OrdersInsertRow{ID: 99}); err == nil || !strings.Contains(err.Error(), `column "quantity" is unset`) || inserter.Rows() != 0 {
		t.Fatalf("partial append error = %v, rows = %d", err, inserter.Rows())
	}
	want := expectedOrders()[0]
	if err := inserter.Append(OrdersInsertRow{
		ID: want.ID, Quantity: cktype.Some(want.Quantity),
		Amount: want.Amount, CreatedAt: want.CreatedAt, Channel: want.Channel,
	}); err != nil {
		t.Fatal(err)
	}
	if inserter.Rows() != 1 {
		t.Fatalf("rows after valid append = %d, want 1", inserter.Rows())
	}
	if err := inserter.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := insertOrder(ctx, drv, OrdersInsertRow{
		ID: want.ID, Amount: want.Amount, CreatedAt: want.CreatedAt, Channel: want.Channel,
	}, orders.ID, orders.Amount, orders.CreatedAt, orders.Channel); err != nil {
		t.Fatal(err)
	}
	if len(drv.batches) != 2 || len(drv.statements) != 2 || drv.statements[1].Format != "Native" ||
		drv.statements[1].SQL != "INSERT INTO `ckom_example_codegen_orders` (`id`, `amount`, `created_at`, `channel`) FORMAT Native" {
		t.Fatalf("unexpected batch requests: %+v", drv.statements)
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
	ddl, err := orders.CreateDDL()
	if err != nil {
		t.Fatal(err)
	}
	if stmts[0].SQL != ddl || !strings.Contains(ddl, "`quantity` UInt32 DEFAULT 2") ||
		!strings.Contains(ddl, "`channel_upper` String MATERIALIZED upper(`channel`)") {
		t.Fatalf("unexpected DDL: %s", stmts[0].SQL)
	}
	if stmts[2].SQL != "INSERT INTO `ckom_example_codegen_orders` (`id`, `amount`, `created_at`, `channel`) FORMAT Native" ||
		stmts[3].SQL != "INSERT INTO `ckom_example_codegen_orders` (`id`, `quantity`, `amount`, `created_at`, `channel`) FORMAT Native" {
		t.Fatalf("unexpected batch headers: %q / %q", stmts[2].SQL, stmts[3].SQL)
	}
	if stmts[4].SQL != stmts[5].SQL || stmts[4].Format != "Native" || stmts[1].Params["ckp_1"] != orders.TableName() {
		t.Fatalf("unexpected binder or scan: %+v / %+v / %+v", stmts[1], stmts[4], stmts[5])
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
