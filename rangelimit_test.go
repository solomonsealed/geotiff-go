package geotiff_test

import (
	"context"
	"fmt"
	"math"
	"sync"
	"testing"

	zarr "github.com/solomonsealed/zarr-go"
)

// rangeLimitStore records the longest range asked of a store, and refuses each
// range longer than limit without passing it on. A suffix asks for -Offset
// bytes. A range to the end has no length of its own, so the file's size sets
// it: it counts as longer than any limit.
type rangeLimitStore struct {
	zarr.Store
	limit int64

	mu         sync.Mutex
	longest    zarr.ByteRange
	longestLen int64
	refused    []zarr.ByteRange
}

// rangeLen returns how many bytes r can return.
func rangeLen(r zarr.ByteRange) int64 {
	switch {
	case r.Offset < 0:
		return -r.Offset
	case r.Length <= 0:
		return math.MaxInt64
	}
	return r.Length
}

func (s *rangeLimitStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	n := rangeLen(r)
	s.mu.Lock()
	if n > s.longestLen {
		s.longest, s.longestLen = r, n
	}
	refuse := n > s.limit
	if refuse {
		s.refused = append(s.refused, r)
	}
	s.mu.Unlock()
	if refuse {
		return nil, true, fmt.Errorf("rangeLimitStore: %v is longer than %d bytes", r, s.limit)
	}
	return s.Store.Get(ctx, key, r)
}

// check fails t if the store refused a range.
func (s *rangeLimitStore) check(t testing.TB) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.refused) > 0 {
		t.Errorf("%d ranges longer than %d bytes, the first %v; the longest %v", len(s.refused), s.limit, s.refused[0], s.longest)
	}
}
