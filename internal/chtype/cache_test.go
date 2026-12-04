package chtype

import (
	"strconv"
	"sync"
	"testing"
)

func TestParseCacheBoundsAndReuse(t *testing.T) {
	const shape = "Nullable(Decimal(18, 4))"
	a, err := Parse(shape)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Parse(shape)
	if err != nil || a != b {
		t.Fatalf("canonical descriptor was not reused: %v", err)
	}
	if _, err := Parse("Nullable(Decimal(18, 4))\x00"); err == nil {
		t.Fatal("type containing NUL passed validation")
	}

	var cache typeCache
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := range parseCacheEntries {
				cache.store(strconv.Itoa(i+worker*parseCacheEntries), a)
			}
		})
	}
	wg.Wait()
	actual := 0
	cache.entries.Range(func(_, _ any) bool {
		actual++
		return true
	})
	if actual != parseCacheEntries || cache.count.Load() != uint32(actual) {
		t.Fatalf("cache holds %d entries with counter %d", actual, cache.count.Load())
	}
}
