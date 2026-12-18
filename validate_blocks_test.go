package geotiff_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/zarr-go/httpstore"
)

// oneBlockBigTIFF returns a BigTIFF with GDAL's layout and one block, and where
// the values of its TileOffsets and TileByteCounts entries are.
func oneBlockBigTIFF(t *testing.T) (data []byte, offAt, countAt uint64) {
	t.Helper()
	src := newMemSource(t, 16, 16, 1, "uint8")
	data = writeCOG(t, cog.Spec{
		Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16,
		Compress: cog.None, BigTIFF: cog.Yes, Overviews: cog.Overviews{Mode: cog.OverviewsNone},
	}, src)
	le := binary.LittleEndian
	ifd := le.Uint64(data[8:])
	for i := range le.Uint64(data[ifd:]) {
		e := ifd + 8 + 20*i
		switch le.Uint16(data[e:]) {
		case 324, 325:
			if le.Uint16(data[e+2:]) != 16 || le.Uint64(data[e+4:]) != 1 {
				t.Fatalf("tag %d is type %d count %d", le.Uint16(data[e:]), le.Uint16(data[e+2:]), le.Uint64(data[e+4:]))
			}
			if le.Uint16(data[e:]) == 324 {
				offAt = e + 12
			} else {
				countAt = e + 12
			}
		}
	}
	if offAt == 0 || countAt == 0 {
		t.Fatal("no TileOffsets or TileByteCounts")
	}
	return data, offAt, countAt
}

// With Full, a block whose byte count is near 2^63 has a trailer past the end of
// any file. The check reports it missing without asking for it. off+count-4 used
// to overflow to a negative offset, which a store takes as a suffix and an HTTP
// server answers with the whole file.
func TestValidateFullTrailerOverflow(t *testing.T) {
	ctx := context.Background()
	data, _, countAt := oneBlockBigTIFF(t)
	binary.LittleEndian.PutUint64(data[countAt:], math.MaxInt64-16)
	// Stand-in for a large file: a megabyte that nothing refers to.
	data = append(data, make([]byte, 1<<20)...)

	var mu sync.Mutex
	var ranges []string
	var sent []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/f.tif" {
			http.NotFound(w, r)
			return
		}
		var n int
		http.ServeContent(countingWriter{w, &n}, r, "f.tif", time.Time{}, bytes.NewReader(data))
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		sent = append(sent, n)
		mu.Unlock()
	}))
	defer srv.Close()
	st, key, err := httpstore.NewObject(srv.URL+"/f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cog.Validate(ctx, st, key, &cog.ValidateOptions{Full: true}); !errors.Is(err, cog.ErrNotGeoTIFF) {
		t.Errorf("Validate: %v, want %v", err, cog.ErrNotGeoTIFF)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, r := range ranges {
		var first, last int64
		if _, err := fmt.Sscanf(r, "bytes=%d-%d", &first, &last); err != nil || first < 0 || last >= int64(len(data)) {
			t.Errorf("request %d: Range %q, %d bytes sent, for a %d-byte file", i, r, sent[i], len(data))
		}
	}
}

// Nor does the check ask for a leader that would start before the file, or a
// trailer whose end overflows: a negative offset is a suffix to a store.
func TestValidateFullBlockOutsideFile(t *testing.T) {
	ctx := context.Background()
	le := binary.LittleEndian
	for _, tc := range []struct {
		name  string
		patch func(data []byte, offAt, countAt uint64)
	}{
		{"leader before the file", func(data []byte, offAt, _ uint64) {
			le.PutUint64(data[offAt:], 2)
		}},
		{"trailer offset overflows", func(data []byte, _, countAt uint64) {
			le.PutUint64(data[countAt:], math.MaxInt64-16)
		}},
		{"trailer end overflows", func(data []byte, offAt, countAt uint64) {
			// The trailer starts at 2^63-7, and its 8 bytes end past 2^63-1.
			le.PutUint64(data[countAt:], math.MaxInt64-le.Uint64(data[offAt:])-2)
		}},
	} {
		data, offAt, countAt := oneBlockBigTIFF(t)
		tc.patch(data, offAt, countAt)
		st := &countingStore{Store: memStore(t, "f.tif", data)}
		if _, err := cog.Validate(ctx, st, "f.tif", &cog.ValidateOptions{Full: true}); !errors.Is(err, cog.ErrNotGeoTIFF) {
			t.Errorf("%s: %v, want %v", tc.name, err, cog.ErrNotGeoTIFF)
		}
		for _, r := range st.requests {
			if r.Offset < 0 || r.Length <= 0 || r.Length > math.MaxInt64-r.Offset {
				t.Errorf("%s: asked for %v (offset %d, length %d)", tc.name, r, r.Offset, r.Length)
			}
		}
	}
}
