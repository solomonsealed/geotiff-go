package geotiff_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

// fuzzLimits keep a fuzzed file from spending the fuzzer's time and memory on one
// input; what matters here is that the limits are honoured without a panic.
var fuzzLimits = geotiff.Limits{
	MaxIFDs:            64,
	MaxTags:            256,
	MaxTagBytes:        1 << 20,
	MaxRequests:        256,
	MaxBlockArrayBytes: 1 << 20,
	MaxBlockBytes:      1 << 20,
	MaxDecodedBytes:    1 << 22,
}

// seedFiles returns small valid files in the layouts the parser handles.
func seedFiles(f *testing.F) [][]byte {
	f.Helper()
	var seeds [][]byte
	add := func(spec cog.Spec, src cog.Source) {
		seeds = append(seeds, writeCOG(f, spec, src))
	}
	for _, comp := range []cog.Compression{cog.None, cog.LZW, cog.Deflate, cog.PackBits, cog.ZSTD, cog.LZMA} {
		add(cog.Spec{
			Width: 40, Height: 30, Bands: 1, DataType: "uint16", BlockSize: 16, Compress: comp,
			Overviews: cog.Overviews{Resampling: cog.Nearest},
			EPSG:      32610, Transform: [6]float64{1, 2, 0, 3, 0, -2}, NoData: 7,
			Metadata: map[string]string{"A": "b & c"},
		}, newMemSource(f, 40, 30, 1, "uint16"))
	}
	add(cog.Spec{Width: 20, Height: 20, Bands: 3, DataType: "float32", BlockSize: 16, Predictor: cog.FloatingPoint, BigTIFF: cog.Yes, Overviews: cog.Overviews{Resampling: cog.Average}}, newMemSource(f, 20, 20, 3, "float32"))
	add(cog.Spec{Width: 20, Height: 20, Bands: 2, DataType: "int16", BlockSize: 16, Predictor: cog.Horizontal, Interleave: cog.Band, Overviews: cog.Overviews{Resampling: cog.Mode}}, newMemSource(f, 20, 20, 2, "int16"))
	return seeds
}

// FuzzOpen is the tag parser and the IFD chain: Open and every accessor on any bytes.
// Open never makes more requests than MaxRequests allows.
func FuzzOpen(f *testing.F) {
	for _, s := range seedFiles(f) {
		f.Add(s)
	}
	// Eight IFDs with as many tags as fuzzLimits allow, their values past the
	// prefix: a request for each value would make about 2000.
	f.Add(manyValues(8, fuzzLimits.MaxTags, func(int) uint32 { return 60000 }))
	f.Fuzz(func(t *testing.T, data []byte) {
		ctx := context.Background()
		mem := zarr.NewMemoryStore()
		mem.Set(ctx, "f", data)
		st := &countingStore{Store: mem}
		file, err := geotiff.Open(ctx, st, "f", &geotiff.Options{PrefixSize: 1 << 12, Limits: fuzzLimits})
		if n := st.count(); n > fuzzLimits.MaxRequests {
			t.Fatalf("Open made %d requests, past %d (error %v)", n, fuzzLimits.MaxRequests, err)
		}
		if err != nil {
			return
		}
		for _, img := range file.AllImages() {
			img.Transform()
			img.EPSG()
			img.NoData()
			img.Metadata("")
			img.BandMetadata(0, "")
			img.Scale(0)
			img.Offset(0)
			img.Unit(0)
			img.Description(0)
			if dir := img.GeoKeys(); dir != nil {
				dir.CRS()
				dir.Encode()
			}
			for _, tag := range img.Tags() {
				tag.Uints()
				tag.Floats()
				tag.Text()
			}
		}
	})
}

// FuzzRead reads every image of any file: block arrays, decoding, predictors, masks.
func FuzzRead(f *testing.F) {
	for _, s := range seedFiles(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		st := zarr.NewMemoryStore()
		st.Set(ctx, "f", data)
		file, err := geotiff.Open(ctx, st, "f", &geotiff.Options{Limits: fuzzLimits})
		if err != nil {
			return
		}
		// Whatever the file says, each image can cost at most a result, block
		// buffers and the block arrays. The store's copies are the file's size.
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		defer func() {
			runtime.ReadMemStats(&after)
			images := uint64(len(file.AllImages()))
			bound := images * (2*(uint64(fuzzLimits.MaxDecodedBytes)+uint64(fuzzLimits.MaxBlockBytes)+uint64(fuzzLimits.MaxBlockArrayBytes)) + 64*uint64(len(data)) + 32<<20)
			if got := after.TotalAlloc - before.TotalAlloc; got > bound {
				t.Fatalf("%d images allocated %d bytes, past %d", images, got, bound)
			}
		}()
		for _, img := range file.AllImages() {
			nd, err := img.Read(ctx, geotiff.Window{}, &geotiff.ReadOptions{Concurrency: 1})
			if err != nil {
				continue
			}
			if len(nd.Data) != nd.Len()*nd.DataType.Size {
				t.Fatalf("%d bytes for shape %v of %s", len(nd.Data), nd.Shape, nd.DataType.Name)
			}
			if w := min(img.Width(), 3); w > 0 {
				if _, err := img.Read(ctx, geotiff.Window{Width: w, Height: 1}, nil); err != nil {
					t.Fatalf("a whole read worked and a window failed: %v", err)
				}
			}
		}
	})
}

// FuzzValidate runs the COG validator on any file. No request it makes may be
// longer than a file's tag values or a block array can be under fuzzLimits, or
// run to the end of the file.
func FuzzValidate(f *testing.F) {
	for _, s := range seedFiles(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		ctx := context.Background()
		mem := zarr.NewMemoryStore()
		mem.Set(ctx, "f", data)
		st := &rangeLimitStore{Store: mem, limit: max(fuzzLimits.MaxTagBytes, fuzzLimits.MaxBlockArrayBytes)}
		cog.Validate(ctx, st, "f", &cog.ValidateOptions{Full: true, Open: &geotiff.Options{Limits: fuzzLimits}})
		st.check(t)
	})
}
