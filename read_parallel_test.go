package geotiff_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

// gauge counts what goes on at once, and the most of it.
type gauge struct{ now, most, total atomic.Int64 }

func (g *gauge) enter() {
	g.total.Add(1)
	n := g.now.Add(1)
	for m := g.most.Load(); n > m && !g.most.CompareAndSwap(m, n); m = g.most.Load() {
	}
}

// slowCodec takes a second for each tile, on the clock of a synctest bubble.
type slowCodec struct {
	codec.Codec
	tiles      gauge
	goroutines atomic.Int64 // the most there were
	fail       int64        // the number of the tile that is corrupt, if not 0
	each       func()
}

func (c *slowCodec) Decode(dst, src []byte, p codec.Params) error {
	c.tiles.enter()
	defer c.tiles.now.Add(-1)
	n := c.tiles.total.Load()
	if c.each != nil {
		c.each()
	}
	time.Sleep(time.Second)
	c.goroutines.Store(max(c.goroutines.Load(), int64(runtime.NumGoroutine())))
	if n == c.fail {
		return codec.ErrCorrupt
	}
	return c.Codec.Decode(dst, src, p)
}

// slowStore takes ten seconds for each request, or until ctx is done.
type slowStore struct {
	zarr.Store
	requests gauge
}

func (s *slowStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.requests.enter()
	defer s.requests.now.Add(-1)
	select {
	case <-time.After(10 * time.Second):
		return s.Store.Get(ctx, key, r)
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

// slowly calls f in a synctest bubble with an image of 64 tiles of 64 KiB and 8
// processors. If a goroutine that f started is still there when f returns, it fails.
func slowly(t *testing.T, opts *geotiff.Options, f func(t *testing.T, img *geotiff.Image, want []byte, st *slowStore, c *slowCodec)) {
	src := newMemSource(t, 2048, 2048, 1, "uint8")
	data := writeCOG(t, cog.Spec{Width: 2048, Height: 2048, Bands: 1, DataType: "uint8", BlockSize: 256, Compress: cog.PackBits, Overviews: cog.Overviews{Mode: cog.OverviewsNone}}, src)
	plain, _ := codec.Lookup(codec.PackBits)
	c := &slowCodec{Codec: plain}
	codec.Register(codec.PackBits, c)
	defer codec.Register(codec.PackBits, plain)
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(8))
	synctest.Test(t, func(t *testing.T) {
		st := &slowStore{Store: memStore(t, "a.tif", data)}
		file, err := geotiff.Open(t.Context(), st, "a.tif", opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := file.Main().BlockInfo(t.Context(), 0, 0, 0); err != nil { // reads the block arrays
			t.Fatal(err)
		}
		st.requests = gauge{}
		f(t, file.Main(), src.data, st, c)
	})
}

// Concurrency is how many tiles a read decodes at once, however few requests they come
// in, how many requests it makes at once, and how many goroutines it takes for both.
func TestReadConcurrency(t *testing.T) {
	for _, tc := range []struct {
		name            string
		concurrency     int
		maxSpan         int64
		limits          geotiff.Limits
		requests        int64
		requestsAtOnce  int64
		tilesAtOnce     int64
		seconds         int
		otherGoroutines int64
	}{
		{"one request", 8, 0, geotiff.Limits{}, 1, 1, 8, 10 + 64/8, 7},
		{"one request, one at a time", 1, 0, geotiff.Limits{}, 1, 1, 1, 10 + 64, 0},
		{"a request for each tile", 8, 1, geotiff.Limits{}, 64, 8, 8, 8 * (10 + 1), 7},
		{"a request for each tile, one at a time", 1, 1, geotiff.Limits{}, 64, 1, 1, 64 * (10 + 1), 0},
		{"more than there are processors", 20, 1, geotiff.Limits{}, 64, 20, 20, 4 * (10 + 1), 19},
		// Three blocks fit in MaxBlockBytes, so no more than three are decoded at once.
		{"little memory", 8, 0, geotiff.Limits{MaxBlockBytes: 3 << 16}, 1, 1, 3, 10 + 22, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slowly(t, &geotiff.Options{Limits: tc.limits}, func(t *testing.T, img *geotiff.Image, want []byte, st *slowStore, c *slowCodec) {
				before, start := int64(runtime.NumGoroutine()), time.Now()
				nd, err := img.Read(t.Context(), geotiff.Window{}, &geotiff.ReadOptions{Concurrency: tc.concurrency, MaxSpan: tc.maxSpan})
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(nd.Data, want) {
					t.Error("wrong pixels")
				}
				if n, most := st.requests.total.Load(), st.requests.most.Load(); n != tc.requests || most != tc.requestsAtOnce {
					t.Errorf("%d requests, %d at once, want %d and %d", n, most, tc.requests, tc.requestsAtOnce)
				}
				if n, most := c.tiles.total.Load(), c.tiles.most.Load(); n != 64 || most != tc.tilesAtOnce {
					t.Errorf("%d tiles decoded, %d at once, want 64 and %d", n, most, tc.tilesAtOnce)
				}
				if d := time.Since(start); d != time.Duration(tc.seconds)*time.Second {
					t.Errorf("%v, want %d s", d, tc.seconds)
				}
				if n := c.goroutines.Load() - before; n > tc.otherGoroutines {
					t.Errorf("%d more goroutines, want at most %d", n, tc.otherGoroutines)
				}
			})
		})
	}
}

// A corrupt tile ends a read with an error that names the tile, and the other tiles are
// not decoded. So does a cancelled context, between two tiles or during a request.
func TestReadStops(t *testing.T) {
	slowly(t, nil, func(t *testing.T, img *geotiff.Image, _ []byte, _ *slowStore, c *slowCodec) {
		c.fail = 10
		_, err := img.Read(t.Context(), geotiff.Window{}, &geotiff.ReadOptions{Concurrency: 8})
		if !errors.Is(err, geotiff.ErrCorrupt) || !strings.Contains(err.Error(), "block (") {
			t.Errorf("a corrupt tile: %v", err)
		}
		if n := c.tiles.total.Load(); n > 16+8 {
			t.Errorf("%d tiles decoded with the tenth corrupt", n)
		}
	})
	slowly(t, nil, func(t *testing.T, img *geotiff.Image, _ []byte, _ *slowStore, c *slowCodec) {
		ctx, cancel := context.WithCancel(t.Context())
		c.each = cancel
		if _, err := img.Read(ctx, geotiff.Window{}, &geotiff.ReadOptions{Concurrency: 8}); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled while decoding: %v", err)
		}
		if n := c.tiles.total.Load(); n > 8 {
			t.Errorf("%d tiles decoded after the first cancelled the read", n)
		}
	})
	slowly(t, nil, func(t *testing.T, img *geotiff.Image, _ []byte, _ *slowStore, c *slowCodec) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if _, err := img.Read(ctx, geotiff.Window{}, &geotiff.ReadOptions{Concurrency: 8, MaxSpan: 1 << 18}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("cancelled during the requests: %v", err)
		}
		if n := c.tiles.total.Load(); n != 0 {
			t.Errorf("%d tiles decoded without data", n)
		}
	})
}
