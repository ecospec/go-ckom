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

	"github.com/MunMunMiao/go-ckom"
)

func TestSessionID(t *testing.T) {
	format := regexp.MustCompile(`^ckom_[0-9a-f]{8}_[0-9a-f]{4}_4[0-9a-f]{3}_[89ab][0-9a-f]{3}_[0-9a-f]{12}$`)
	first, second := ckom.CreateSessionID(), ckom.CreateSessionID()
	if !format.MatchString(first) || !format.MatchString(second) || first == second {
		t.Fatalf("invalid session IDs: %q / %q", first, second)
	}
}

func TestSessionLifecycle(t *testing.T) {
	// runSession also checks that the closed handle rejects execution before sending.
	recorded, err := recordSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	reqs := recorded.Requests()
	if len(reqs) != 9 {
		t.Fatalf("got %d requests, want 9", len(reqs))
	}
	sql := []string{
		"CREATE TABLE `ckom_example_session_products`",
		"INSERT INTO `ckom_example_session_products`",
		"CREATE TEMPORARY TABLE `ckom_example_session_staging`",
		"INSERT INTO `ckom_example_session_staging`",
		"EXISTS TEMPORARY TABLE `ckom_example_session_staging`",
		"SELECT `p`.`product_name`, `s`.`units` FROM `ckom_example_session_staging` AS `s` INNER JOIN `ckom_example_session_products` AS `p` ON (`s`.`product_id` = `p`.`product_id`) ORDER BY `s`.`product_id` ASC",
		"DROP TEMPORARY TABLE IF EXISTS `ckom_example_session_staging`",
		"EXISTS TEMPORARY TABLE `ckom_example_session_staging`",
		"DROP TABLE `ckom_example_session_products` SYNC",
	}
	sessions := []string{"", "", captureSessionID, captureSessionID, "", captureSessionID, captureSessionID, captureSessionID, ""}
	for i, req := range reqs {
		if !strings.HasPrefix(req.SQL, sql[i]) || req.SessionID != sessions[i] {
			t.Errorf("request %d = (%q, %q), want prefix %q and session %q", i, req.SQL, req.SessionID, sql[i], sessions[i])
		}
	}
	if !reqs[7].SessionCheck || reqs[4].SessionCheck || reqs[3].Settings["async_insert"] != "0" ||
		!strings.Contains(reqs[3].Body, "(99, 5)") {
		t.Fatalf("unexpected isolation requests or staging body: %+v / %+v / %+v", reqs[3], reqs[4], reqs[7])
	}
}

func TestSessionCapture(t *testing.T) {
	payload, err := capture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if payload.Transport != "http" || len(payload.Statements) != 9 || payload.Statements[5].Format != "JSON" ||
		payload.Statements[3].Format != "Values" {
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
		if payload.Name != "session-temp-table" || len(payload.Statements) == 0 {
			t.Fatalf("unexpected capture payload: %+v", payload)
		}
		previous = out
	}
}
