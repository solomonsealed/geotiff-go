// Command memcheck writes a synthetic COG and reports the memory and time it took.
// It builds natively and for GOOS=js GOARCH=wasm, where it stands in for a Worker:
// its Output holds the first 8 MiB as a multipart upload holds part 1, and otherwise
// keeps one 8 MiB part at a time, as the exporter's partWriter does.
//
//	go run ./internal/memcheck -width 20000 -height 20000 -levels supplied
//	GOOS=js GOARCH=wasm go run -exec "$(go env GOROOT)/lib/wasm/go_js_wasm_exec" ./internal/memcheck ...
package main

import (
	"context"
	"crypto/sha256"
	"flag"
	"fmt"
	"hash"
	"os"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

// synth generates pixels from their position, the same at every call. Noise in the
// low bits keeps compression honest.
type synth struct {
	w, h, bands int
	dt          zarr.DataType
	levels      []cog.Size
}

func (s *synth) Levels() []cog.Size { return s.levels }

func (s *synth) Read(_ context.Context, level int, win geotiff.Window) (*zarr.NDArray, error) {
	size := s.dt.Size
	out := make([]byte, s.bands*win.Width*win.Height*size)
	i := 0
	for b := range s.bands {
		for y := win.Row; y < win.Row+win.Height; y++ {
			for x := win.Col; x < win.Col+win.Width; x++ {
				v := uint32(x/8+y/8+b*3+level) ^ (uint32(x)*2654435761+uint32(y)*40503)>>27
				for k := range size {
					out[i+k] = byte(v >> (8 * k))
				}
				i += size
			}
		}
	}
	return &zarr.NDArray{Shape: []uint64{uint64(s.bands), uint64(win.Height), uint64(win.Width)}, DataType: s.dt, Data: out}, nil
}

// sparseOutput writes to a file and leaves zero runs as holes, for a very large file
// on a small disk.
type sparseOutput struct {
	f   *os.File
	pos int64
}

func (o *sparseOutput) Write(b []byte) (int, error) {
	const page = 1 << 14
	for off := 0; off < len(b); off += page {
		end := min(off+page, len(b))
		for _, c := range b[off:end] {
			if c != 0 {
				if _, err := o.f.WriteAt(b[off:end], o.pos+int64(off)); err != nil {
					return 0, err
				}
				break
			}
		}
	}
	o.pos += int64(len(b))
	return len(b), nil
}

func (o *sparseOutput) PatchStart(offset int, b []byte) error {
	_, err := o.f.WriteAt(b, int64(offset))
	return err
}

// markers makes pixels zero except the first row of each 512-pixel tile, which holds
// its position, so a reader can tell if offsets are wrong.
type markers struct{ *synth }

func (s markers) Read(ctx context.Context, level int, win geotiff.Window) (*zarr.NDArray, error) {
	nd, err := s.synth.Read(ctx, level, win)
	if err != nil {
		return nil, err
	}
	size := s.dt.Size
	for b := range s.bands {
		for y := win.Row; y < win.Row+win.Height; y++ {
			row := nd.Data[(b*win.Height+y-win.Row)*win.Width*size:]
			for x := range win.Width {
				v := uint32(0)
				if y%512 == 0 {
					v = uint32((win.Col+x)/512+y/512*7+level*131)%250 + 1
				}
				for k := range size {
					row[x*size+k] = byte(v >> (8 * k))
				}
			}
		}
	}
	return nd, nil
}

// partOutput is an Output like an R2 multipart upload: part 1 stays until the end for
// its patch, and each later part lives in memory only until it fills.
type partOutput struct {
	part1 []byte
	part  []byte
	size  int64
	hash  hash.Hash
}

const partSize = 8 << 20

func (o *partOutput) Write(b []byte) (int, error) {
	n := len(b)
	o.size += int64(n)
	if room := partSize - len(o.part1); room > 0 {
		k := min(room, len(b))
		o.part1 = append(o.part1, b[:k]...)
		b = b[k:]
	}
	for len(b) > 0 {
		k := min(partSize-len(o.part), len(b))
		o.part = append(o.part, b[:k]...)
		b = b[k:]
		if len(o.part) == partSize {
			o.hash.Write(o.part) // an upload would send it here
			o.part = o.part[:0]
		}
	}
	return n, nil
}

func (o *partOutput) PatchStart(offset int, b []byte) error {
	if offset+len(b) > len(o.part1) {
		return fmt.Errorf("a header of %d bytes past part 1", len(b))
	}
	copy(o.part1[offset:], b)
	return nil
}

func main() {
	width := flag.Int("width", 20000, "image width")
	height := flag.Int("height", 20000, "image height")
	bands := flag.Int("bands", 1, "bands")
	dtName := flag.String("dtype", "uint16", "data type")
	compress := flag.String("compress", "DEFLATE", "compression")
	block := flag.Int("blocksize", 512, "tile size")
	levels := flag.String("levels", "supplied", "supplied, build or none")
	resampling := flag.String("resampling", "AVERAGE", "resampling, when building")
	tempDir := flag.String("temp", "", "directory for temporary overview tiles, when building; the default is memory")
	outName := flag.String("o", "", "write to this file; the default is a stand-in for a multipart upload")
	limit := flag.Int64("memlimit", 0, "GOMEMLIMIT in MiB")
	sparse := flag.Bool("sparse", false, "write position markers, and leave zeros as holes in the file")
	concurrency := flag.Int("concurrency", 0, "tiles encoded at once")
	readTiles := flag.Int("readtiles", 0, "tiles across per read")
	flag.Parse()

	if *limit > 0 {
		debug.SetMemoryLimit(*limit << 20)
	}
	dt, err := zarr.ParseDataType(*dtName)
	if err != nil {
		fatal(err)
	}
	src := &synth{w: *width, h: *height, bands: *bands, dt: dt}
	spec := cog.Spec{
		Width: *width, Height: *height, Bands: *bands, DataType: *dtName,
		BlockSize: *block, Compress: cog.Compression(*compress), Concurrency: *concurrency, ReadTiles: *readTiles,
		EPSG: 32610, Transform: [6]float64{500000, 10, 0, 5000000, 0, -10},
	}
	switch *levels {
	case "supplied":
		w, h := *width, *height
		for w > *block || h > *block {
			w, h = max(w/2, 1), max(h/2, 1)
			src.levels = append(src.levels, cog.Size{Width: w, Height: h})
		}
	case "build":
		spec.Overviews.Resampling = cog.Resampling(*resampling)
		spec.Overviews.Mode = cog.OverviewsIgnoreExisting
		if *tempDir != "" {
			spec.Overviews.Temp = zarr.NewLocalStore(*tempDir)
		}
	case "none":
		spec.Overviews.Mode = cog.OverviewsNone
	default:
		fatal(fmt.Errorf("levels %q", *levels))
	}

	var peakSys, peakHeap atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	sample := func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if m.Sys > peakSys.Load() {
			peakSys.Store(m.Sys)
		}
		if m.HeapAlloc > peakHeap.Load() {
			peakHeap.Store(m.HeapAlloc)
		}
	}
	go func() {
		defer close(done)
		t := time.NewTicker(50 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				sample()
			case <-stop:
				sample()
				return
			}
		}
	}()

	start := time.Now()
	var size int64
	ctx := context.Background()
	if *outName != "" {
		f, err := os.Create(*outName)
		if err != nil {
			fatal(err)
		}
		if *sparse {
			out := &sparseOutput{f: f}
			if err := cog.Write(ctx, out, spec, markers{src}); err != nil {
				fatal(err)
			}
			if err := f.Truncate(out.pos); err != nil {
				fatal(err)
			}
			size = out.pos
		} else {
			if err := cog.Write(ctx, cog.NewFileOutput(f), spec, src); err != nil {
				fatal(err)
			}
			fi, err := f.Stat()
			if err != nil {
				fatal(err)
			}
			size = fi.Size()
		}
		if err := f.Close(); err != nil {
			fatal(err)
		}
	} else {
		out := &partOutput{part1: make([]byte, 0, partSize), part: make([]byte, 0, partSize), hash: sha256.New()}
		if err := cog.Write(ctx, out, spec, src); err != nil {
			fatal(err)
		}
		size = out.size
	}
	elapsed := time.Since(start)
	close(stop)
	<-done
	fmt.Printf("%s/%s: %d x %d x %d %s %s, overviews %s: %.2f GiB in %.1f s, peak heap %.1f MiB, peak Go memory from the OS %.1f MiB\n",
		runtime.GOOS, runtime.GOARCH, *width, *height, *bands, *dtName, *compress, *levels,
		float64(size)/(1<<30), elapsed.Seconds(), float64(peakHeap.Load())/(1<<20), float64(peakSys.Load())/(1<<20))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "memcheck:", err)
	os.Exit(1)
}
