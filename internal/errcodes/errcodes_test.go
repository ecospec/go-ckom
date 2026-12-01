package errcodes

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"testing"
)

func TestClosedSets(t *testing.T) {
	if ClickHouseErrorCount != 647 || len(ClickHouseErrorNames) != 647 || len(ClickHouseEntries()) != 647 {
		t.Fatal("want exactly 647 ClickHouse error entries")
	}
	if HTTPStatusCount != 64 || len(HTTPStatusCodes) != 64 || len(AssignedHTTPStatuses()) != 64 {
		t.Fatal("want exactly 64 HTTP statuses")
	}
	for code, want := range map[int]string{
		0: "OK", 53: "TYPE_MISMATCH", 373: "SESSION_IS_LOCKED", 386: "NO_COMMON_TYPE", 1004: "STARTUP_SCRIPTS_ERROR",
	} {
		if name, ok := LookupClickHouseError(code); !ok || name != want {
			t.Errorf("LookupClickHouseError(%d) = %q, %t; want %q, true", code, name, ok, want)
		}
	}
	for _, code := range []int{5, 14, -1, 1005} {
		if name, ok := LookupClickHouseError(code); ok || name != "" {
			t.Errorf("unexpected ClickHouse entry %d = %q, %t", code, name, ok)
		}
	}
	for _, status := range []int{104, 418, 503} {
		if !IsAssignedHTTPStatus(status) {
			t.Errorf("missing assigned HTTP status %d", status)
		}
	}
	for _, status := range []int{99, 427, 509, 512} {
		if IsAssignedHTTPStatus(status) {
			t.Errorf("unexpected assigned HTTP status %d", status)
		}
	}
	if !maps.Equal(ClickHouseErrorNames, clickHouseErrorNames) || !maps.Equal(HTTPStatusCodes, httpStatusCodes) {
		t.Fatal("exported maps differ from the canonical lookup tables")
	}
	for _, entry := range ClickHouseEntries() {
		if name, ok := LookupClickHouseError(entry.Code); !ok || name != entry.Name {
			t.Errorf("inconsistent ClickHouse lookup for %+v", entry)
		}
	}
	for _, status := range AssignedHTTPStatuses() {
		if !IsAssignedHTTPStatus(status) {
			t.Errorf("inconsistent HTTP lookup for %d", status)
		}
	}
}

func TestCanonicalDigestParity(t *testing.T) {
	const want = "2c7a3e4dd80f08f3ac552c32cf6698942a8fe3bfb8a7d979066ffa4c8a496925"
	digest := sha256.Sum256(CanonicalDigestJSON())
	if got := hex.EncodeToString(digest[:]); got != want {
		t.Errorf("canonical SHA-256 = %s; want %s", got, want)
	}
}

func TestCanonicalDataIsolatedFromCallers(t *testing.T) {
	defer func() {
		ClickHouseErrorNames[0] = "OK"
		delete(ClickHouseErrorNames, 5)
		HTTPStatusCodes[104] = true
		delete(HTTPStatusCodes, 427)
	}()
	originalJSON := string(CanonicalDigestJSON())
	ClickHouseErrorNames[0] = "modified"
	ClickHouseErrorNames[5] = "added"
	delete(HTTPStatusCodes, 104)
	HTTPStatusCodes[427] = true

	entries := ClickHouseEntries()
	statuses := AssignedHTTPStatuses()
	encoded := CanonicalDigestJSON()
	entries[0] = ErrorEntry{5, "modified"}
	statuses[0] = 427
	encoded[0] = '!'

	if got, ok := LookupClickHouseError(0); !ok || got != "OK" {
		t.Errorf("caller mutation changed canonical entry 0 to %q, %t", got, ok)
	}
	if _, ok := LookupClickHouseError(5); ok || !IsAssignedHTTPStatus(104) || IsAssignedHTTPStatus(427) {
		t.Error("caller mutation changed canonical membership")
	}
	if !slices.Equal(ClickHouseEntries(), clickHouseEntries[:]) || ClickHouseEntries()[0] != (ErrorEntry{0, "OK"}) {
		t.Error("caller mutation changed the canonical entries")
	}
	if !slices.Equal(AssignedHTTPStatuses(), assignedHTTPStatuses[:]) || AssignedHTTPStatuses()[0] != 100 {
		t.Error("caller mutation changed the canonical status list")
	}
	if string(CanonicalDigestJSON()) != originalJSON {
		t.Error("caller mutation changed canonical JSON")
	}
}
