// Package errcodes provides closed ClickHouse error code lookups.
package errcodes

import (
	"strconv"
	"strings"
	"sync"
)

var chNames = sync.OnceValue(func() map[int]string {
	m := make(map[int]string, 647)
	for pair := range strings.FieldsSeq(clickHouseData) {
		c, name, _ := strings.Cut(pair, ":")
		n, _ := strconv.Atoi(c)
		m[n] = name
	}
	return m
})

func LookupClickHouseError(code int) (string, bool) { name, ok := chNames()[code]; return name, ok }
