package geotiff_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	zarr "github.com/solomonsealed/zarr-go"
)

// farApart is what a hostile server can offer: a BigTIFF of bands planar bands, each one
// side x side tile of zeros in ZSTD. The tiles are the same few bytes, 2 MiB apart, so
// that a read of one pixel fetches each in a request of its own. The bytes between them
// never have to exist.
type farApart struct {
	head, tile []byte
}

const farApartStep = 2 << 20

func newFarApart(t testing.TB, side, bands int) *farApart {
	tile, err := codec.Encode(codec.ZSTD, nil, make([]byte, side*side), codec.Params{RowBytes: side, BitsPerSample: 8})
	if err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	entries := [][3]uint64{ // tag, type, value: all but the last two have one value
		{256, 4, uint64(side)}, {257, 4, uint64(side)}, {258, 3, 8}, {259, 3, codec.ZSTD}, {262, 3, 1}, {277, 3, uint64(bands)}, {284, 3, 2},
		{322, 4, uint64(side)}, {323, 4, uint64(side)}, {324, 16, 0}, {325, 16, 0},
	}
	arrays := 16 + 8 + 20*len(entries) + 8
	b := make([]byte, arrays+16*bands)
	copy(b, "II+\x00\x08\x00\x00\x00")
	le.PutUint64(b[8:], 16)
	le.PutUint64(b[16:], uint64(len(entries)))
	for i, e := range entries {
		at := 24 + 20*i
		le.PutUint16(b[at:], uint16(e[0]))
		le.PutUint16(b[at+2:], uint16(e[1]))
		le.PutUint64(b[at+4:], 1)
		le.PutUint64(b[at+12:], e[2])
		if e[0] == 324 || e[0] == 325 {
			le.PutUint64(b[at+4:], uint64(bands))
			le.PutUint64(b[at+12:], uint64(arrays)+(e[0]-324)*8*uint64(bands))
		}
	}
	for i := range bands {
		le.PutUint64(b[arrays+8*i:], uint64(farApartStep*(i+1)))
		le.PutUint64(b[arrays+8*bands+8*i:], uint64(len(tile)))
	}
	return &farApart{head: b, tile: tile}
}

func (s *farApart) Get(_ context.Context, _ string, r zarr.ByteRange) ([]byte, bool, error) {
	out := make([]byte, r.Length)
	if r.Offset < farApartStep {
		copy(out, s.head[min(r.Offset, int64(len(s.head))):])
	} else {
		copy(out, s.tile[r.Offset%farApartStep:])
	}
	return out, true, nil
}

// A read holds no more decoded tiles at once than fit in Limits.MaxBlockBytes together,
// however many goroutines it has.
func TestReadHoldsMaxBlockBytes(t *testing.T) {
	const side, bands = 4096, 32 // tiles of 16 MiB
	st := newFarApart(t, side, bands)
	for _, fit := range []int64{1, 3} {
		f, err := geotiff.Open(context.Background(), st, "a.tif", &geotiff.Options{Concurrency: 16, Limits: geotiff.Limits{MaxBlockBytes: fit * side * side}})
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		nd, err := f.Main().Read(context.Background(), geotiff.Window{Width: 1, Height: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&after)
		if !bytes.Equal(nd.Data, make([]byte, bands)) {
			t.Error("wrong pixels")
		}
		if got, most := after.TotalAlloc-before.TotalAlloc, uint64(fit*side*side+8<<20); got > most {
			t.Errorf("a read of %d bytes allocated %d MiB with room for %d tiles of 16 MiB", len(nd.Data), got>>20, fit)
		}
	}
}
