package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ecospec/go-ckom/ckexec"
)

func TestSessionID(t *testing.T) {
	format := regexp.MustCompile(`^ckom_[0-9a-f]{8}_[0-9a-f]{4}_4[0-9a-f]{3}_[89ab][0-9a-f]{3}_[0-9a-f]{12}$`)
	first, second := ckexec.CreateSessionID(), ckexec.CreateSessionID()
	if !format.MatchString(first) || !format.MatchString(second) || first == second {
		t.Fatalf("invalid session IDs: %q / %q", first, second)
	}
}

func TestSessionLifecycle(t *testing.T) {
	// runSession also checks that the closed handle rejects execution before sending.
	reqs, err := recordSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 12 {
		t.Fatalf("got %d requests, want 12", len(reqs))
	}
	prefixes := []string{
		"CREATE TABLE `ckom_example_session_products`",
		"INSERT INTO `ckom_example_session_products`",
		"CREATE TEMPORARY TABLE `ckom_example_session_staging`",
		"CREATE TEMPORARY TABLE `ckom_example_session_adjustments`",
		"INSERT INTO `ckom_example_session_staging`",
		"INSERT INTO `ckom_example_session_adjustments`",
		"EXISTS TEMPORARY TABLE `ckom_example_session_staging`",
		"WITH `staged_orders` AS (",
		"DROP TEMPORARY TABLE IF EXISTS `ckom_example_session_adjustments`",
		"DROP TEMPORARY TABLE IF EXISTS `ckom_example_session_staging`",
		"EXISTS TEMPORARY TABLE `ckom_example_session_staging`",
		"DROP TABLE IF EXISTS `ckom_example_session_products` SYNC",
	}
	sessions := []string{
		"", "",
		captureSessionID, captureSessionID, captureSessionID, captureSessionID,
		"",
		captureSessionID, captureSessionID, captureSessionID, captureSessionID,
		"",
	}
	for i, req := range reqs {
		if !strings.HasPrefix(req.stmt.SQL, prefixes[i]) || req.sessionID != sessions[i] {
			t.Errorf("request %d = (%q, %q), want prefix %q and session %q", i, req.stmt.SQL, req.sessionID, prefixes[i], sessions[i])
		}
	}
	if !reqs[10].sessionCheck || reqs[6].sessionCheck || reqs[4].stmt.Settings["async_insert"] != "0" ||
		!strings.Contains(reqs[4].stmt.SQL, "(99, 5)") || !strings.Contains(reqs[7].stmt.SQL, "INNER JOIN `ckom_example_session_products` AS `p`") {
		t.Fatalf("unexpected isolation requests or CTE join: %+v / %+v / %+v / %+v", reqs[4], reqs[6], reqs[7], reqs[10])
	}
}

func TestSessionCapture(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if payload.Transport != "http" || len(payload.Statements) != 12 || payload.Statements[7].Format != "JSON" {
		t.Fatalf("unexpected capture: %+v", payload)
	}
	if payload.Statements[7].Settings["join_use_nulls"] != "1" {
		t.Fatalf("expected outer-join CTE to force join_use_nulls=1: %+v", payload.Statements[7])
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
		if payload.Name != "session-temp-table" || len(payload.Statements) == 0 {
			t.Fatalf("unexpected capture payload: %+v", payload)
		}
		previous = out
	}
}
