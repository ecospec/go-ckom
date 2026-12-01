// Package errcodes provides the closed ClickHouse and HTTP telemetry code sets.
package errcodes

import (
	"bytes"
	"encoding/json/v2"
	"maps"
	"slices"
	"sync"
)

// ErrorEntry pairs a ClickHouse error code with its canonical name.
type ErrorEntry struct {
	Code int
	Name string
}

const (
	ClickHouseErrorCount = 647
	HTTPStatusCount      = 64
)

var clickHouseErrorNames = func() map[int]string {
	names := make(map[int]string, len(clickHouseEntries))
	for _, entry := range clickHouseEntries {
		names[entry.Code] = entry.Name
	}
	return names
}()

var httpStatusCodes = func() map[int]bool {
	statuses := make(map[int]bool, len(assignedHTTPStatuses))
	for _, status := range assignedHTTPStatuses {
		statuses[status] = true
	}
	return statuses
}()

// ClickHouseErrorNames is a mutable snapshot. Use LookupClickHouseError for
// canonical lookups regardless of caller changes to the snapshot.
var ClickHouseErrorNames = maps.Clone(clickHouseErrorNames)

// HTTPStatusCodes is a mutable snapshot. Use IsAssignedHTTPStatus for
// canonical lookups regardless of caller changes to the snapshot.
var HTTPStatusCodes = maps.Clone(httpStatusCodes)

// LookupClickHouseError returns the canonical name for an assigned code.
func LookupClickHouseError(code int) (name string, ok bool) {
	name, ok = clickHouseErrorNames[code]
	return
}

// IsAssignedHTTPStatus reports whether status is in the frozen IANA registry.
func IsAssignedHTTPStatus(status int) bool {
	return httpStatusCodes[status]
}

// ClickHouseEntries returns a fresh copy of the canonical ClickHouse pairs.
func ClickHouseEntries() []ErrorEntry {
	return slices.Clone(clickHouseEntries[:])
}

// AssignedHTTPStatuses returns a fresh copy of the canonical HTTP status list.
func AssignedHTTPStatuses() []int {
	return slices.Clone(assignedHTTPStatuses[:])
}

var canonicalJSON = sync.OnceValue(func() []byte {
	var data struct {
		ClickHouse [ClickHouseErrorCount][2]any `json:"clickhouse"`
		HTTP       [HTTPStatusCount]int         `json:"http"`
	}
	for i, entry := range clickHouseEntries {
		data.ClickHouse[i] = [2]any{entry.Code, entry.Name}
	}
	data.HTTP = assignedHTTPStatuses
	encoded, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return encoded
})

// CanonicalDigestJSON returns the ordered tables as compact JSON, with each
// ClickHouse entry encoded as a two-element array.
func CanonicalDigestJSON() []byte {
	return bytes.Clone(canonicalJSON())
}
