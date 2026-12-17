package consistency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

// memOpen opens file bytes as a store with one key.
func memOpen(t *testing.T, ctx context.Context, data []byte) *geotiff.File {
	t.Helper()
	st := zarr.NewMemoryStore()
	if err := st.Set(ctx, "f.tif", data); err != nil {
		t.Fatal(err)
	}
	f, err := geotiff.Open(ctx, st, "f.tif", nil)
	if err != nil {
		t.Fatalf("opening Go's file: %v", err)
	}
	return f
}

// specFor turns how gencorpus.py asked GDAL for a COG into the same Spec.
func specFor(t *testing.T, img *geotiff.Image, e manifestEntry) cog.Spec {
	t.Helper()
	s, err := cog.SpecFromImage(img)
	if err != nil {
		t.Fatal(err)
	}
	s.Compress = cog.Compression(e.Compress)
	switch e.Predictor {
	case 2:
		s.Predictor = cog.Horizontal
	case 3:
		s.Predictor = cog.FloatingPoint
	}
	s.BlockSize = e.BlockSize
	s.Level = e.Level
	if e.EPSG != 0 || e.NoCRS {
		s.EPSG = e.EPSG
		s.GeoKeys = nil
	}
	s.GeoTIFFVersion = e.GeoTIFFVersion
	if e.Overviews != "" {
		s.Overviews.Mode = cog.OverviewMode(e.Overviews)
	}
	s.Overviews.Count = e.OverviewCount
	if e.Interleave == "BAND" {
		s.Interleave = cog.Band
	}
	if e.BigTIFF {
		s.BigTIFF = cog.Yes
	}
	s.Overviews.Resampling = cog.Resampling(e.Resampling)
	s.Concurrency = 2
	return s
}

// compareStructure requires that two COGs have the same ghost area, IFDs in the same
// order with the same tags and values apart from block offsets and counts, and tiles
// in the same order.
func compareStructure(t *testing.T, ctx context.Context, want, got *geotiff.File) {
	t.Helper()
	if want.BigTIFF() != got.BigTIFF() {
		t.Errorf("BigTIFF %v, GDAL has %v", got.BigTIFF(), want.BigTIFF())
	}
	if want.FirstIFDOffset() != got.FirstIFDOffset() {
		t.Errorf("first IFD at %d, GDAL has %d", got.FirstIFDOffset(), want.FirstIFDOffset())
	}
	if fmt.Sprint(want.Structural()) != fmt.Sprint(got.Structural()) {
		t.Errorf("ghost area %v, GDAL has %v", got.Structural(), want.Structural())
	}
	wi, gi := want.AllImages(), got.AllImages()
	if len(wi) != len(gi) {
		t.Fatalf("%d IFDs, GDAL has %d", len(gi), len(wi))
	}
	type block struct {
		image, band, index int
		off                int64
	}
	var wantBlocks, gotBlocks []block
	for i := range wi {
		w, g := wi[i], gi[i]
		if w.IFDOffset() != g.IFDOffset() {
			t.Errorf("IFD %d at %d, GDAL has %d", i, g.IFDOffset(), w.IFDOffset())
		}
		wt, gt := w.Tags(), g.Tags()
		if len(wt) != len(gt) {
			t.Errorf("IFD %d: tags %v, GDAL has %v", i, tagIDs(gt), tagIDs(wt))
			continue
		}
		for k := range wt {
			a, b := wt[k], gt[k]
			if a.ID != b.ID || a.Type != b.Type || a.Count != b.Count {
				t.Errorf("IFD %d tag %d: type %d count %d; GDAL has tag %d type %d count %d", i, b.ID, b.Type, b.Count, a.ID, a.Type, a.Count)
				continue
			}
			if a.ID == geotiff.TagTileOffsets || a.ID == geotiff.TagTileByteCounts {
				continue
			}
			if !bytes.Equal(a.Bytes(), b.Bytes()) {
				t.Errorf("IFD %d tag %d: %q, GDAL has %q", i, a.ID, b.Bytes(), a.Bytes())
			}
		}
		for band := range bandBlocks(w) {
			across, down := w.Blocks()
			for y := range down {
				for x := range across {
					off, _, err := w.BlockInfo(ctx, x, y, band)
					if err != nil {
						t.Fatal(err)
					}
					wantBlocks = append(wantBlocks, block{i, band, y*across + x, off})
					off, _, err = g.BlockInfo(ctx, x, y, band)
					if err != nil {
						t.Fatal(err)
					}
					gotBlocks = append(gotBlocks, block{i, band, y*across + x, off})
				}
			}
		}
	}
	byOffset := func(a, b block) int {
		switch {
		case a.off < b.off:
			return -1
		case a.off > b.off:
			return 1
		}
		return 0
	}
	slices.SortFunc(wantBlocks, byOffset)
	slices.SortFunc(gotBlocks, byOffset)
	for i := range wantBlocks {
		a, b := wantBlocks[i], gotBlocks[i]
		if a.image != b.image || a.band != b.band || a.index != b.index {
			t.Errorf("tile %d in the file is image %d band %d block %d, GDAL has image %d band %d block %d", i, b.image, b.band, b.index, a.image, a.band, a.index)
			break
		}
	}
}

func bandBlocks(img *geotiff.Image) int {
	if img.PlanarConfig() == geotiff.PlanarPlanar {
		return img.Bands()
	}
	return 1
}

func tagIDs(tags []geotiff.Tag) []uint16 {
	out := make([]uint16, len(tags))
	for i, t := range tags {
		out[i] = t.ID
	}
	return out
}

// comparePixels requires that both files read the same in every IFD.
func comparePixels(t *testing.T, ctx context.Context, want, got *geotiff.File) {
	t.Helper()
	wi, gi := want.AllImages(), got.AllImages()
	for i := range wi {
		if i >= len(gi) {
			return
		}
		a, err := wi[i].Read(ctx, geotiff.Window{}, nil)
		if err != nil {
			t.Fatalf("IFD %d of GDAL's file: %v", i, err)
		}
		b, err := gi[i].Read(ctx, geotiff.Window{}, nil)
		if err != nil {
			t.Fatalf("IFD %d of Go's file: %v", i, err)
		}
		if !bytes.Equal(a.Data, b.Data) {
			t.Errorf("IFD %d decodes differently", i)
		}
	}
}

// goDir is where Go's files wait for the oracle in a live run.
var (
	goDirOnce sync.Once
	goDir     string
)

func goWrittenDir(t *testing.T) string {
	goDirOnce.Do(func() {
		var err error
		goDir, err = os.MkdirTemp("", "geotiff-go-written-")
		if err != nil {
			t.Fatal(err)
		}
	})
	return goDir
}

// validateWritten runs both validators and gdalinfo on a Go-written file, and
// requires the first two pass and the third say LAYOUT=COG.
func validateWritten(t *testing.T, o *oracle, name string, data []byte) bool {
	t.Helper()
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	dir := goWrittenDir(t)
	file := hash + ".tif"
	if live() {
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o644); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(filepath.Join(dir, file))
	}
	req := map[string]any{"file": file, "sha256": hash, "root": dir}

	var gv struct {
		Errors    []string `json:"errors"`
		Warnings  []string `json:"warnings"`
		Exception string   `json:"exception"`
		Crash     string   `json:"crash"`
	}
	err := o.call("gdal_validate", req, &gv)
	if errors.Is(err, errNoRecording) {
		return false // this file's bytes depend on a Go compressor's version
	}
	if err != nil {
		var pe *pyError
		if errors.As(err, &pe) && strings.Contains(pe.Message, "GEOTIFF_GDAL_PYTHON") {
			t.Skip("GEOTIFF_GDAL_PYTHON is not set")
		}
		t.Fatal(err)
	}
	if gv.Crash != "" || gv.Exception != "" || len(gv.Errors) > 0 {
		t.Errorf("GDAL's validator rejects Go's file: %+v", gv)
	}
	var rv struct {
		Valid    bool     `json:"valid"`
		Errors   []string `json:"errors"`
		Warnings []string `json:"warnings"`
	}
	if err := o.call("rio_cogeo_validate", req, &rv); err != nil {
		t.Fatal(err)
	}
	if !rv.Valid {
		t.Errorf("rio cogeo validate --strict rejects Go's file: %+v", rv)
	}
	var info describeResult
	if err := o.call("gdalinfo", req, &info); err != nil {
		t.Fatal(err)
	}
	if info.Structure["LAYOUT"] != "COG" {
		t.Errorf("gdalinfo does not report LAYOUT=COG: %v", info.Structure)
	}
	return true
}

// TestWriteMatchesGDAL writes every COG in the corpus again from its pixels and the
// options GDAL had, with the overviews it holds, and compares the files. NONE, LZW
// and PackBits must match byte for byte; others in structure and values.
func TestWriteMatchesGDAL(t *testing.T) {
	dir, m := corpus(t)
	o := getOracle(t)
	st := zarr.NewLocalStore(dir)
	for _, name := range corpusNames(t) {
		e := m[name]
		if e.Kind != "cog" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f, err := geotiff.Open(ctx, st, name, nil)
			if err != nil {
				t.Fatal(err)
			}
			img := f.Main()
			spec := specFor(t, img, e)
			var out cog.Buffer
			if err := cog.Write(ctx, &out, spec, cog.NewImageSource(img)); err != nil {
				t.Fatalf("writing: %v", err)
			}
			want, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			got := memOpen(t, ctx, out.Bytes())
			compareStructure(t, ctx, f, got)
			identical := false
			switch e.Compress {
			case "NONE", "LZW", "PACKBITS":
				if !e.Mask {
					// A mask's tiles are always Deflate, so only whole files
					// with no mask can match.
					if !bytes.Equal(want, out.Bytes()) {
						t.Errorf("not byte-identical to GDAL's file: %s", firstDifference(want, out.Bytes()))
					} else {
						identical = true
					}
				} else {
					compareImageryTiles(t, ctx, f, got, want, out.Bytes())
				}
			}
			comparePixels(t, ctx, f, got)
			validated := validateWritten(t, o, name, out.Bytes())
			summary.add(func(s *summaryCounts) {
				s.written++
				if identical {
					s.byteIdentical++
				} else {
					s.valueIdentical++
				}
				if validated {
					s.validated++
				}
			})
		})
	}
}

// compareImageryTiles requires byte-identical tiles in a file's imagery IFDs.
func compareImageryTiles(t *testing.T, ctx context.Context, want, got *geotiff.File, wd, gd []byte) {
	t.Helper()
	wi, gi := want.AllImages(), got.AllImages()
	for i := range wi {
		if wi[i].IsMask() {
			continue
		}
		across, down := wi[i].Blocks()
		for y := range down {
			for x := range across {
				ao, as, err := wi[i].BlockInfo(ctx, x, y, 0)
				if err != nil {
					t.Fatal(err)
				}
				bo, bs, err := gi[i].BlockInfo(ctx, x, y, 0)
				if err != nil {
					t.Fatal(err)
				}
				if as != bs || !bytes.Equal(wd[ao:ao+as], gd[bo:bo+bs]) {
					t.Errorf("IFD %d tile (%d, %d) differs from GDAL's", i, x, y)
				}
			}
		}
	}
}

func firstDifference(a, b []byte) string {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			lo := max(i-8, 0)
			return fmt.Sprintf("byte %d: GDAL %x, Go %x (GDAL %d bytes, Go %d)", i, a[lo:min(i+8, len(a))], b[lo:min(i+8, len(b))], len(a), len(b))
		}
	}
	return fmt.Sprintf("lengths: GDAL %d, Go %d", len(a), len(b))
}

// TestOverviewsMatchGDAL builds the overviews of the corpus's COGs with GDAL's
// options and compares them with GDAL's. Nearest and mode must be identical.
// Average must be identical for integer types and stay within a tolerance recorded
// here for floats.
func TestOverviewsMatchGDAL(t *testing.T) {
	dir, m := corpus(t)
	o := getOracle(t)
	st := zarr.NewLocalStore(dir)
	type diff struct {
		pixels, different int64
		maxULP            uint64
	}
	var mu sync.Mutex
	diffs := map[string]*diff{}
	t.Run("files", func(t *testing.T) {
		for _, name := range corpusNames(t) {
			e := m[name]
			if e.Kind != "cog" || !e.Built || e.Resampling == "" {
				continue
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				f, err := geotiff.Open(ctx, st, name, nil)
				if err != nil {
					t.Fatal(err)
				}
				img := f.Main()
				spec := specFor(t, img, e)
				spec.Overviews.Mode = cog.OverviewsIgnoreExisting
				// The corpus was made on arm64, which fuses by default, and every
				// processor has to match it; see TestAverageWithoutFusing.
				spec.Overviews.FusedArithmetic = new(true)
				var out cog.Buffer
				if err := cog.Write(ctx, &out, spec, cog.NewImageSource(img)); err != nil {
					t.Fatalf("writing: %v", err)
				}
				got := memOpen(t, ctx, out.Bytes())
				compareStructure(t, ctx, f, got)
				ovs, gotOvs := img.Overviews(), got.Main().Overviews()
				if len(ovs) != len(gotOvs) {
					t.Fatalf("%d overviews, GDAL has %d", len(gotOvs), len(ovs))
				}
				for i := range ovs {
					a, err := ovs[i].Read(ctx, geotiff.Window{}, nil)
					if err != nil {
						t.Fatal(err)
					}
					b, err := gotOvs[i].Read(ctx, geotiff.Window{}, nil)
					if err != nil {
						t.Fatal(err)
					}
					different, ulp := compareArrays(a, b)
					identical := different == 0
					summary.add(func(s *summaryCounts) {
						s.overviewLevels++
						if identical {
							s.overviewIdentical++
						}
					})
					key := e.Resampling + "/" + e.DataType
					mu.Lock()
					d := diffs[key]
					if d == nil {
						d = &diff{}
						diffs[key] = d
					}
					d.pixels += int64(a.Len())
					d.different += different
					d.maxULP = max(d.maxULP, ulp)
					mu.Unlock()
					limit, why := overviewTolerance(e)
					if ulp > limit {
						t.Errorf("overview %d: %d of %d pixels differ from GDAL's, by up to %d ULPs; allowed %d (%s)", i, different, a.Len(), ulp, limit, why)
					}
					if e.Mask {
						am, err := ovs[i].Mask().Read(ctx, geotiff.Window{}, nil)
						if err != nil {
							t.Fatal(err)
						}
						bm, err := gotOvs[i].Mask().Read(ctx, geotiff.Window{}, nil)
						if err != nil {
							t.Fatal(err)
						}
						if !bytes.Equal(am.Data, bm.Data) {
							t.Errorf("overview %d: mask differs from GDAL's", i)
						}
					}
				}
				validateWritten(t, o, name, out.Bytes())
			})
		}
	})
	var keys []string
	for k := range diffs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		d := diffs[k]
		t.Logf("%-20s %8d pixels, %6d differ, by up to %d ULPs", k, d.pixels, d.different, d.maxULP)
	}
}

// overviewTolerance gives the most ULPs a built overview may differ from GDAL's.
func overviewTolerance(e manifestEntry) (uint64, string) {
	return 0, "must be identical"
}

// TestAverageWithoutFusing records how far the arithmetic that rounds twice, the
// default on processors other than arm64, lands from the corpus, which an arm64 build
// of GDAL made, where the compiler fuses multiply-adds. Only 64-bit types differ at
// all.
func TestAverageWithoutFusing(t *testing.T) {
	dir, m := corpus(t)
	st := zarr.NewLocalStore(dir)
	type diff struct {
		pixels, different int64
		maxULP            uint64
		maxRelative       float64
	}
	diffs := map[string]*diff{}
	ctx := context.Background()
	for _, name := range corpusNames(t) {
		e := m[name]
		if e.Kind != "cog" || !e.Built || e.Resampling != "AVERAGE" || e.DataType == "" || e.Mask {
			continue
		}
		f, err := geotiff.Open(ctx, st, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		img := f.Main()
		spec := specFor(t, img, e)
		spec.Overviews.Mode = cog.OverviewsIgnoreExisting
		spec.Overviews.FusedArithmetic = new(false)
		var out cog.Buffer
		if err := cog.Write(ctx, &out, spec, cog.NewImageSource(img)); err != nil {
			t.Fatal(err)
		}
		got := memOpen(t, ctx, out.Bytes())
		for i, ov := range img.Overviews() {
			a, err := ov.Read(ctx, geotiff.Window{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := got.Main().Overviews()[i].Read(ctx, geotiff.Window{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			different, ulp := compareArrays(a, b)
			d := diffs[e.DataType]
			if d == nil {
				d = &diff{}
				diffs[e.DataType] = d
			}
			d.pixels += int64(a.Len())
			d.different += different
			d.maxULP = max(d.maxULP, ulp)
			d.maxRelative = max(d.maxRelative, largestRelative(a, b))
		}
	}
	var keys []string
	for k := range diffs {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		d := diffs[k]
		t.Logf("%-8s %6d pixels, %5d differ, by up to %d ULPs, relative %.3g", k, d.pixels, d.different, d.maxULP, d.maxRelative)
		limit, ok := averageTolerance[k]
		switch {
		case !ok && d.different != 0:
			t.Errorf("%s: %d pixels differ, and %s must be identical", k, d.different, k)
		case ok && d.maxRelative > limit:
			t.Errorf("%s: a relative difference of %g, past the recorded %g", k, d.maxRelative, limit)
		}
	}
}

// averageTolerance is the largest relative difference between GDAL's arm64 wheel and
// the arithmetic without fusing, by data type: only the types averaged in doubles and
// written back in 64 bits show it at all.
var averageTolerance = map[string]float64{
	"float64": 1e-15,
	"int64":   1e-15,
	"uint64":  1e-15,
}

// largestRelative returns the largest |a-b|/max(|a|,|b|) between two arrays.
func largestRelative(a, b *zarr.NDArray) float64 {
	values := func(n *zarr.NDArray) []float64 {
		out := make([]float64, n.Len())
		le := binary.LittleEndian
		for i := range out {
			switch n.DataType.Name {
			case "float32":
				out[i] = float64(math.Float32frombits(le.Uint32(n.Data[4*i:])))
			case "float64":
				out[i] = math.Float64frombits(le.Uint64(n.Data[8*i:]))
			case "int64":
				out[i] = float64(int64(le.Uint64(n.Data[8*i:])))
			case "uint64":
				out[i] = float64(le.Uint64(n.Data[8*i:]))
			}
		}
		return out
	}
	var worst float64
	x, y := values(a), values(b)
	for i := range x {
		if x[i] == y[i] || x[i] != x[i] || y[i] != y[i] {
			continue
		}
		worst = max(worst, math.Abs(x[i]-y[i])/max(math.Abs(x[i]), math.Abs(y[i])))
	}
	return worst
}

// compareArrays counts differing elements and the largest difference in units in the
// last place, treating all NaNs as equal.
func compareArrays(a, b *zarr.NDArray) (different int64, maxULP uint64) {
	if len(a.Data) != len(b.Data) {
		return int64(a.Len()), math.MaxUint64
	}
	size := a.DataType.Size
	le := binary.LittleEndian
	for i := 0; i < len(a.Data); i += size {
		x, y := a.Data[i:i+size], b.Data[i:i+size]
		if bytes.Equal(x, y) {
			continue
		}
		var ulp uint64
		switch a.DataType.Name {
		case "float32":
			fx, fy := math.Float32frombits(le.Uint32(x)), math.Float32frombits(le.Uint32(y))
			if fx != fx && fy != fy {
				continue
			}
			ulp = absDiff(uint64(orderedF32(le.Uint32(x))), uint64(orderedF32(le.Uint32(y))))
		case "float64":
			fx, fy := math.Float64frombits(le.Uint64(x)), math.Float64frombits(le.Uint64(y))
			if fx != fx && fy != fy {
				continue
			}
			ulp = absDiff(orderedF64(le.Uint64(x)), orderedF64(le.Uint64(y)))
		default:
			var ux, uy uint64
			for k := range size {
				ux |= uint64(x[k]) << (8 * k)
				uy |= uint64(y[k]) << (8 * k)
			}
			ulp = absDiff(ux, uy)
		}
		different++
		maxULP = max(maxULP, ulp)
	}
	return different, maxULP
}

func absDiff(a, b uint64) uint64 {
	if a > b {
		return a - b
	}
	return b - a
}

// orderedF32 maps a float's bits to integers that sort like the floats.
func orderedF32(v uint32) uint32 {
	if v&(1<<31) != 0 {
		return 1<<31 - v&^(1<<31)
	}
	return v + 1<<31
}

func orderedF64(v uint64) uint64 {
	if v&(1<<63) != 0 {
		return 1<<63 - v&^(1<<63)
	}
	return v + 1<<63
}

// countingStore counts requests.
type countingStore struct {
	zarr.Store
	mu    sync.Mutex
	count int
}

func (s *countingStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	s.count++
	s.mu.Unlock()
	return s.Store.Get(ctx, key, r)
}

// TestOpenTakesOneRequest measures the plan's claim on the corpus: the first 16 KiB of
// a file with GDAL's layout holds every IFD, so Open makes one request. A file smaller
// than that is excluded: a store may refuse the range, and Open then asks for less.
func TestOpenTakesOneRequest(t *testing.T) {
	dir, m := corpus(t)
	st := zarr.NewLocalStore(dir)
	ctx := context.Background()
	checked := 0
	for _, name := range corpusNames(t) {
		if m[name].Kind != "cog" {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() < 16<<10 {
			continue
		}
		c := &countingStore{Store: st}
		f, err := geotiff.Open(ctx, c, name, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.count != 1 {
			t.Errorf("%s: %d requests for %d IFDs", name, c.count, len(f.AllImages()))
		}
		checked++
	}
	t.Logf("%d COGs of 16 KiB or more opened in one request", checked)
	if checked == 0 {
		t.Error("no file was large enough")
	}
}

// TestValidateMatchesGDAL runs cog.Validate and GDAL's validator on the files made to
// break it and on every COG, and requires the same warnings and errors, word for word.
func TestValidateMatchesGDAL(t *testing.T) {
	dir, m := corpus(t)
	o := getOracle(t)
	st := zarr.NewLocalStore(dir)
	for _, name := range corpusNames(t) {
		e := m[name]
		if e.Kind != "validate" && e.Kind != "cog" && e.Kind != "gtiff" && e.Kind != "edge" && e.Kind != "rio_cogeo" {
			continue
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			var gv struct {
				Errors    []string       `json:"errors"`
				Warnings  []string       `json:"warnings"`
				Details   map[string]any `json:"details"`
				Exception *string        `json:"exception"`
				Crash     *string        `json:"crash"`
			}
			err := o.call("gdal_validate", fileRequest(name, nil), &gv)
			if err != nil {
				var pe *pyError
				if errors.As(err, &pe) && strings.Contains(pe.Message, "GEOTIFF_GDAL_PYTHON") {
					t.Skip("GEOTIFF_GDAL_PYTHON is not set")
				}
				t.Fatal(err)
			}
			r, verr := cog.Validate(ctx, st, name, &cog.ValidateOptions{Full: true})
			switch {
			case gv.Exception != nil || gv.Crash != nil:
				// GDAL could not open or read it. Reading may still succeed where
				// its Python script crashed, so only an unopenable file must fail.
				if gv.Exception != nil && verr == nil {
					t.Errorf("GDAL's validator says %q, cog.Validate accepted it", *gv.Exception)
				}
				return
			case verr != nil:
				t.Fatalf("GDAL's validator ran and cog.Validate failed: %v", verr)
			}
			if !slices.Equal(nilToEmpty(gv.Errors), nilToEmpty(r.Errors)) {
				t.Errorf("errors\n  Go:   %q\n  GDAL: %q", r.Errors, gv.Errors)
			}
			if !slices.Equal(nilToEmpty(gv.Warnings), nilToEmpty(r.Warnings)) {
				t.Errorf("warnings\n  Go:   %q\n  GDAL: %q", r.Warnings, gv.Warnings)
			}
			summary.add(func(s *summaryCounts) {
				s.validatorFiles++
				s.validatorMessages += int64(len(gv.Errors) + len(gv.Warnings))
			})
		})
	}
}

func nilToEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
