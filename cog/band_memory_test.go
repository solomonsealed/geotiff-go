package cog

import (
	"context"
	"runtime"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	zarr "github.com/solomonsealed/zarr-go"
)

// zeroBands is a BandSource of zeros. It notes the memory in use whenever the writer goes
// on to another band: once for each band while the overviews are built, and again while
// the image itself is written.
type zeroBands struct {
	last int
	held []uint64
}

func (z *zeroBands) Levels() []Size { return nil }

func (z *zeroBands) Read(context.Context, int, geotiff.Window) (*zarr.NDArray, error) {
	panic("a BandSource is read by band")
}

func (z *zeroBands) ReadBand(_ context.Context, _, band int, w geotiff.Window) (*zarr.NDArray, error) {
	if band != z.last {
		z.last = band
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		z.held = append(z.held, m.HeapAlloc)
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("uint16"), Data: make([]byte, 2*w.Width*w.Height)}, nil
}

type discardOutput struct{}

func (discardOutput) Write(b []byte) (int, error)  { return len(b), nil }
func (discardOutput) PatchStart(int, []byte) error { return nil }

// Building the overviews of a band-interleaved image from a BandSource holds one band at
// a time: nothing is left of the bands before it but their tiles in the temporary store,
// which is on disk here, and nothing of those once they are in the file.
func TestBandSourceHoldsOneBand(t *testing.T) {
	const bands, side = 32, 1024 // a band is 2 MiB
	src := &zeroBands{last: -1}
	err := Write(context.Background(), discardOutput{}, Spec{
		Width: side, Height: side, Bands: bands, DataType: "uint16", Compress: None, Interleave: Band, BlockSize: 256,
		Overviews: Overviews{Resampling: Average, Temp: zarr.NewLocalStore(t.TempDir())}, Concurrency: 1,
	}, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(src.held) != 2*bands {
		t.Fatalf("the writer went on to another band %d times", len(src.held))
	}
	for what, at := range map[string]int{"before the last band's overviews": bands - 1, "after the overviews are written": bands} {
		if grown := int64(src.held[at]) - int64(src.held[0]); grown > 4<<20 {
			t.Errorf("%s, the writer holds %.1f MiB more than at the start", what, float64(grown)/(1<<20))
		}
	}
}
