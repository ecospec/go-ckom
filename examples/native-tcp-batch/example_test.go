package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"os/exec"
	"reflect"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/cksql"
)

func TestNativeCapture(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if payload.Name != "native-tcp-batch" || payload.Transport != "native" || len(payload.Statements) != 6 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	create, err := readings.CreateDDL()
	if err != nil {
		t.Fatal(err)
	}
	drop, err := cksql.SQL("DROP TABLE IF EXISTS ? SYNC", readings).ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	selectSQL, err := readingQuery().ToSQL()
	if err != nil {
		t.Fatal(err)
	}
	const insert = "INSERT INTO `ckom_example_native_readings` (`id`, `units`) FORMAT Native"
	const stream = "SELECT `ckom_example_native_readings`.`id`, `ckom_example_native_readings`.`units` FROM `ckom_example_native_readings` WHERE `ckom_example_native_readings`.`id` >= {ckp_1:UInt64} ORDER BY `ckom_example_native_readings`.`id` ASC"
	if selectSQL.Statement != stream {
		t.Fatalf("readingQuery ToSQL = %q", selectSQL.Statement)
	}
	for i, want := range []string{
		create,
		insert,
		insert,
		stream,
		"SELECT count(), sum(`ckom_example_native_readings`.`units`) FROM `ckom_example_native_readings`",
		drop.Statement,
	} {
		got := payload.Statements[i]
		if got.SQL != want {
			t.Errorf("statement %d = %q, want %q", i, got.SQL, want)
		}
		if i >= 1 && i <= 4 && got.Format != "Native" {
			t.Errorf("statement %d format = %q, want Native", i, got.Format)
		}
	}
	request := payload.Statements[3]
	if !maps.Equal(request.Params, map[string]string{"ckp_1": "1"}) ||
		!maps.Equal(request.Settings, map[string]string{"max_block_size": "2"}) {
		t.Fatalf("unexpected stream metadata: %+v", request)
	}
}

func TestNativeBatchAndStream(t *testing.T) {
	stub := &stubNativeDriver{}
	if err := run(t.Context(), stub); err != nil {
		t.Fatal(err)
	}
	want := [][]reading{{{1, 10}, {2, 20}}, {{3, 30}, {4, 40}}, {{5, 50}}}
	if !reflect.DeepEqual(stub.blocks, want) {
		t.Fatalf("flushed blocks = %v, want %v", stub.blocks, want)
	}
	if stub.stream == nil || !stub.stream.closed || stub.stream.offset != 5 {
		t.Fatalf("stream was not fully consumed and closed: %+v", stub.stream)
	}
	if len(stub.statements) != 6 {
		t.Fatalf("recorded statements = %d, want 6", len(stub.statements))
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
		if payload.Name != "native-tcp-batch" || len(payload.Statements) == 0 {
			t.Fatalf("unexpected capture payload: %+v", payload)
		}
		previous = out
	}
}
