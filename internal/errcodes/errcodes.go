// Package errcodes provides closed ClickHouse and HTTP telemetry code lookups.
package errcodes

import (
	"strconv"
	"strings"
	"sync"
)

var (
	chOnce   sync.Once
	chNames  map[int]string
	httpOnce sync.Once
	httpSet  map[int]bool
)

// LookupClickHouseError returns the canonical name for an assigned ClickHouse error code.
func LookupClickHouseError(code int) (string, bool) {
	chOnce.Do(func() {
		chNames = make(map[int]string, 647)
		for pair := range strings.FieldsSeq(clickHouseData) {
			c, name, _ := strings.Cut(pair, ":")
			n, err := strconv.Atoi(c)
			if err != nil {
				panic(err)
			}
			chNames[n] = name
		}
	})
	name, ok := chNames[code]
	return name, ok
}

// IsAssignedHTTPStatus reports whether status is in the frozen IANA registry.
func IsAssignedHTTPStatus(status int) bool {
	httpOnce.Do(func() {
		httpSet = make(map[int]bool, 64)
		for s := range strings.FieldsSeq(httpData) {
			n, err := strconv.Atoi(s)
			if err != nil {
				panic(err)
			}
			httpSet[n] = true
		}
	})
	return httpSet[status]
}
