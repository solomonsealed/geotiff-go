package cog

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/codec"
	"github.com/solomonsealed/geotiff-go/geokeys"
	zarr "github.com/solomonsealed/zarr-go"
)

// ramp is a Source of generated pixels. It counts its reads.
type ramp struct {
	width, height, bands int
	dt                   zarr.DataType
	reads                atomic.Int64
	maxRead              atomic.Int64
	levels               []Size
	mask                 bool
}

func newRamp(t testing.TB, w, h, bands int, dt string) *ramp {
	t.Helper()
	d, err := zarr.ParseDataType(dt)
	if err != nil {
		t.Fatal(err)
	}
	return &ramp{width: w, height: h, bands: bands, dt: d}
}

func (r *ramp) Levels() []Size { return r.levels }

func (r *ramp) sizeOf(level int) (int, int) {
	if level == 0 {
		return r.width, r.height
	}
	l := r.levels[level-1]
	return l.Width, l.Height
}

func (r *ramp) Read(_ context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	r.reads.Add(1)
	lw, lh := r.sizeOf(level)
	if w.Col < 0 || w.Row < 0 || w.Col+w.Width > lw || w.Row+w.Height > lh {
		return nil, fmt.Errorf("window %+v outside level %d of %d x %d", w, level, lw, lh)
	}
	n := r.bands * w.Width * w.Height * r.dt.Size
	for {
		cur := r.maxRead.Load()
		if int64(n) <= cur || r.maxRead.CompareAndSwap(cur, int64(n)) {
			break
		}
	}
	out := make([]byte, n)
	i := 0
	for b := range r.bands {
		for y := w.Row; y < w.Row+w.Height; y++ {
			for x := w.Col; x < w.Col+w.Width; x++ {
				v := uint64(x*3+y*5+b*7+level) % 251
				for k := range r.dt.Size {
					out[i] = byte(v >> (8 * k))
					i++
				}
			}
		}
	}
	return &zarr.NDArray{Shape: []uint64{uint64(r.bands), uint64(w.Height), uint64(w.Width)}, DataType: r.dt, Data: out}, nil
}

func (r *ramp) ReadMask(_ context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	out := make([]byte, w.Width*w.Height)
	for i := range out {
		if (w.Row+i/w.Width)%5 != 0 {
			out[i] = 255
		}
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: maskType, Data: out}, nil
}

func write(t *testing.T, s Spec, src Source) []byte {
	t.Helper()
	var out Buffer
	if err := Write(context.Background(), &out, s, src); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func open(t *testing.T, data []byte) (*geotiff.File, zarr.Store) {
	t.Helper()
	st := zarr.NewMemoryStore()
	st.Set(context.Background(), "f.tif", data)
	f, err := geotiff.Open(context.Background(), st, "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, st
}

// The zero Spec takes GDAL's defaults: LZW, 512-pixel tiles and no predictor.
func TestZeroSpecDefaults(t *testing.T) {
	src := newRamp(t, 100, 100, 1, "uint8")
	f, _ := open(t, write(t, Spec{Width: 100, Height: 100, Bands: 1, DataType: "uint8"}, src))
	img := f.Main()
	if img.Compression() != 5 {
		t.Errorf("compression %d, want LZW", img.Compression())
	}
	if w, h := img.TileSize(); w != 512 || h != 512 {
		t.Errorf("tile size %d x %d", w, h)
	}
	if img.Predictor() != 1 {
		t.Errorf("predictor %d", img.Predictor())
	}
	if f.BigTIFF() {
		t.Error("BigTIFF")
	}
	if len(img.Overviews()) != 0 {
		t.Errorf("%d overviews for an image that fits a tile", len(img.Overviews()))
	}
}

func TestResamplingMustBeGiven(t *testing.T) {
	src := newRamp(t, 1000, 700, 1, "uint8")
	err := Write(context.Background(), &Buffer{}, Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8"}, src)
	if !errors.Is(err, ErrSpec) || !strings.Contains(err.Error(), "Resampling") {
		t.Errorf("got %v", err)
	}
	// With no overviews to build, it needs none.
	if err := Write(context.Background(), &Buffer{}, Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8", Overviews: Overviews{Mode: OverviewsNone}}, src); err != nil {
		t.Errorf("OverviewsNone: %v", err)
	}
}

func TestBadSpecs(t *testing.T) {
	src := newRamp(t, 16, 16, 1, "uint8")
	good := Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16}
	for name, change := range map[string]func(*Spec){
		"no width":      func(s *Spec) { s.Width = 0 },
		"no height":     func(s *Spec) { s.Height = -1 },
		"no bands":      func(s *Spec) { s.Bands = 0 },
		"too many":      func(s *Spec) { s.Bands = 70000 },
		"data type":     func(s *Spec) { s.DataType = "complex64" },
		"block":         func(s *Spec) { s.BlockSize = 17 },
		"compress":      func(s *Spec) { s.Compress = "JPEG" },
		"predictor":     func(s *Spec) { s.Predictor = "NOPE" },
		"fp on ints":    func(s *Spec) { s.Predictor = FloatingPoint },
		"pred packbits": func(s *Spec) { s.Compress = PackBits; s.Predictor = Horizontal },
		"pred none":     func(s *Spec) { s.Compress = None; s.Predictor = Horizontal },
		"pred lzma":     func(s *Spec) { s.Compress = LZMA; s.Predictor = Horizontal },
		"interleave":    func(s *Spec) { s.Interleave = "LINE" },
		"mask band":     func(s *Spec) { s.Interleave = Band; s.Mask = true },
		"mode":          func(s *Spec) { s.Overviews.Mode = "SOME" },
		"version":       func(s *Spec) { s.GeoTIFFVersion = "2.0" },
		"band info":     func(s *Spec) { s.BandInfo = make([]BandInfo, 2) },
		"nodata":        func(s *Spec) { s.NoData = "nan" },
		"mask source":   func(s *Spec) { s.Mask = true },
		"unknown epsg":  func(s *Spec) { s.EPSG = 1 },
		"concurrency":   func(s *Spec) { s.Concurrency = -1 },
		"palette":       func(s *Spec) { s.Photometric = geotiff.PhotometricPalette },
	} {
		s := good
		change(&s)
		var err error
		if name == "mask source" {
			err = Write(context.Background(), &Buffer{}, s, plainSource{src})
		} else {
			err = Write(context.Background(), &Buffer{}, s, src)
		}
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// plainSource hides a ramp's ReadMask.
type plainSource struct{ r *ramp }

func (p plainSource) Levels() []Size { return p.r.Levels() }
func (p plainSource) Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	return p.r.Read(ctx, level, w)
}

// A source that gives the wrong shape, type or size is an error, not a bad file.
func TestBadSourceArrays(t *testing.T) {
	spec := Spec{Width: 32, Height: 32, Bands: 1, DataType: "uint8", BlockSize: 32}
	for name, nd := range map[string]*zarr.NDArray{
		"nil":   nil,
		"type":  {Shape: []uint64{1, 32, 32}, DataType: zarr.MustDataType("uint16"), Data: make([]byte, 2048)},
		"shape": {Shape: []uint64{1, 16, 32}, DataType: maskType, Data: make([]byte, 512)},
		"data":  {Shape: []uint64{1, 32, 32}, DataType: maskType, Data: make([]byte, 10)},
	} {
		err := Write(context.Background(), &Buffer{}, spec, fixedSource{nd})
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// A 2-D array is fine for one band.
	nd := &zarr.NDArray{Shape: []uint64{32, 32}, DataType: maskType, Data: make([]byte, 1024)}
	if err := Write(context.Background(), &Buffer{}, spec, fixedSource{nd}); err != nil {
		t.Errorf("2-D: %v", err)
	}
}

type fixedSource struct{ nd *zarr.NDArray }

func (fixedSource) Levels() []Size { return nil }
func (f fixedSource) Read(context.Context, int, geotiff.Window) (*zarr.NDArray, error) {
	return f.nd, nil
}

func TestBigTIFFDecision(t *testing.T) {
	cases := []struct {
		name string
		spec Spec
		big  bool
	}{
		{"small", Spec{Width: 1000, Height: 1000, Bands: 1, DataType: "uint8"}, false},
		{"just under", Spec{Width: 65000, Height: 65000, Bands: 1, DataType: "uint8", Compress: None}, false},
		{"just under, Deflate", Spec{Width: 65000, Height: 65000, Bands: 1, DataType: "uint8", Compress: Deflate}, false},
		{"over if LZW makes it larger", Spec{Width: 65000, Height: 65000, Bands: 1, DataType: "uint8", Compress: LZW}, true},
		{"just under, LZW", Spec{Width: 54000, Height: 54000, Bands: 1, DataType: "uint8", Compress: LZW}, false},
		{"over", Spec{Width: 70000, Height: 70000, Bands: 1, DataType: "uint8"}, true},
		{"over by bands", Spec{Width: 40000, Height: 40000, Bands: 3, DataType: "uint8"}, true},
		{"over by type", Spec{Width: 40000, Height: 40000, Bands: 1, DataType: "float32"}, true},
		{"forced on", Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BigTIFF: Yes}, true},
		{"forced off", Spec{Width: 70000, Height: 70000, Bands: 1, DataType: "uint8", BigTIFF: No}, false},
	}
	for _, c := range cases {
		s := c.spec
		if err := s.normalize(); err != nil {
			t.Fatal(err)
		}
		p, err := newPlan(&s, nil)
		if err != nil {
			t.Fatal(err)
		}
		if p.big != c.big {
			t.Errorf("%s: BigTIFF %v (worst case %d)", c.name, p.big, p.worstCase())
		}
	}
}

// hostileTiles returns tiles that make an encoder's output larger than its input: noise,
// bytes in which no pair of neighbours comes twice in 65536, so that LZW finds no string
// in its table, and a byte and two pairs in turns, the worst for PackBits.
func hostileTiles(n int) map[string][]byte {
	rng := rand.New(rand.NewPCG(5, 6))
	noise, pairs, runs := make([]byte, n), make([]byte, n), make([]byte, n)
	var step [256]byte
	for i := range n {
		noise[i] = byte(rng.Uint32())
		runs[i] = []byte{1, 2, 2, 3, 3}[i%5] + byte(i/5%7)*4
		if i%65536 == 0 {
			clear(step[:])
		} else {
			b := pairs[i-1]
			pairs[i] = b + step[b]
			step[b]++
		}
	}
	return map[string][]byte{"noise": noise, "pairs": pairs, "runs": runs}
}

// No tile encodes to more than maxEncoded.
func TestMaxEncoded(t *testing.T) {
	for _, rowBytes := range []int{16, 130, 2048} {
		for _, rows := range []int{16, 256} {
			for name, tile := range hostileTiles(rows * rowBytes) {
				for _, comp := range codec.Registered() {
					for _, level := range []int{1, 0, 9} {
						if comp == codec.LZMA && len(tile) > 1<<16 { // slow
							continue
						}
						enc, err := codec.Encode(comp, nil, tile, codec.Params{RowBytes: rowBytes, BitsPerSample: 8, Level: level})
						if err != nil {
							t.Fatal(err)
						}
						if limit := maxEncoded(comp, int64(len(tile)), int64(rows)); int64(len(enc)) > limit {
							t.Errorf("%s, %d rows of %d bytes of %s, level %d: %d bytes, more than %d", codec.Name(comp), rows, rowBytes, name, level, len(enc), limit)
						}
					}
				}
			}
		}
	}
}

// discard is an Output that keeps nothing.
type discard struct{}

func (discard) Write(b []byte) (int, error)  { return len(b), nil }
func (discard) PatchStart(int, []byte) error { return nil }

// The largest image for which Auto stays with classic TIFF has to fit into 4 GiB even if
// no tile compresses, and has to come close to them.
func TestLargestClassicFileFits(t *testing.T) {
	const side = 128
	for _, compress := range []Compression{None, LZW, Deflate, PackBits, ZSTD, LZMA} {
		tag, err := compress.tag()
		if err != nil {
			t.Fatal(err)
		}
		var worst []byte
		for _, tile := range hostileTiles(side * side) {
			enc, err := codec.Encode(tag, nil, tile, codec.Params{RowBytes: side, BitsPerSample: 8})
			if err != nil {
				t.Fatal(err)
			}
			if len(enc) > len(worst) {
				worst = enc
			}
		}
		planOf := func(rows int) *plan { // an image of 8 x rows tiles
			s := Spec{Width: 8 * side, Height: rows * side, Bands: 1, DataType: "uint8", BlockSize: side, Compress: compress,
				Overviews: Overviews{Mode: OverviewsNone}}
			if err := s.normalize(); err != nil {
				t.Fatal(err)
			}
			p, err := newPlan(&s, nil)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		p := planOf(sort.Search(1<<16, func(rows int) bool { return planOf(rows + 1).big }))
		w := &writer{plan: p, out: discard{}, pos: p.size}
		img := p.levels[0].image
		for i := range img.blockCount() {
			if err := w.emit(img, i, worst); err != nil {
				t.Errorf("%s: tile %d of %d: %v", compress, i, img.blockCount(), err)
				break
			}
		}
		if w.pos < math.MaxUint32/100*98 {
			t.Errorf("%s: BigTIFF already for a file of %d bytes at most", compress, w.pos)
		}
	}
}

func TestBigTIFFFileReads(t *testing.T) {
	src := newRamp(t, 300, 200, 2, "int16")
	f, _ := open(t, write(t, Spec{Width: 300, Height: 200, Bands: 2, DataType: "int16", BlockSize: 64, BigTIFF: Yes, Overviews: Overviews{Resampling: Nearest}}, src))
	if !f.BigTIFF() {
		t.Fatal("not BigTIFF")
	}
	nd, err := f.Main().Read(context.Background(), geotiff.Window{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := src.Read(context.Background(), 0, geotiff.Window{Width: 300, Height: 200})
	if !bytes.Equal(nd.Data, want.Data) {
		t.Error("pixels differ")
	}
}

// A classic file that outgrows 32-bit offsets must fail, not wrap around.
func TestClassicOverflow(t *testing.T) {
	w := &writer{plan: &plan{}, out: &Buffer{}, pos: math.MaxUint32 - 10}
	img := &tiffImage{offsets: make([]uint64, 1), counts: make([]uint64, 1)}
	if err := w.emit(img, 0, make([]byte, 100)); !errors.Is(err, ErrSpec) {
		t.Errorf("got %v", err)
	}
}

func TestPlanLayoutRules(t *testing.T) {
	if got := overviewBlockSize(512); got != 512 {
		t.Errorf("512: %d", got)
	}
	for _, b := range []int{16, 32, 48, 96, 100, 5000, 8192} {
		if got := overviewBlockSize(b); got != 128 {
			t.Errorf("%d: %d, want 128", b, got)
		}
	}
	for _, c := range []struct {
		big         bool
		comp, count int
		tile        int64
		want        uint16
	}{
		{false, 1, 12, 65536, tiffTypeLong},
		{false, 1, 12, 65535, tiffTypeShort},
		{false, 5, 12, 6553, tiffTypeLong},
		{false, 5, 12, 6552, tiffTypeShort},
		{false, 32773, 12, 16, tiffTypeLong}, // PackBits has no assumption
		{false, 1, 1, 16, tiffTypeLong},      // one tile is always wide
		{true, 1, 1, 16, tiffTypeLong8},
		{true, 1, 12, 65536, tiffTypeLong},
		{true, 1, 12, 16, tiffTypeShort},
		{true, 1, 12, 1 << 33, tiffTypeLong8},
	} {
		if got := byteCountsType(c.big, c.comp, c.count, c.tile); got != c.want {
			t.Errorf("%+v: type %d", c, got)
		}
	}
	for v, want := range map[float64][2]uint32{300: {300, 1}, 150.5: {301, 2}, 72: {72, 1}, 0.25: {1, 4}} {
		if n, d := doubleToRational(v); n != want[0] || d != want[1] {
			t.Errorf("%v: %d/%d", v, n, d)
		}
	}
}

func TestEscapeXML(t *testing.T) {
	for in, want := range map[string]string{
		`a<b>&"c'`:      "a&lt;b&gt;&amp;&quot;c'",
		"tab\there\nnl": "tab\there\nnl",
		"bell\x07":      "bell",
		"\xef\xbb\xbfx": "&#xFEFF;x",
		"Köln — 東京":     "Köln — 東京",
	} {
		if got := escapeXML(in, true); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	if got := escapeXML(`"`, false); got != `"` {
		t.Errorf("quotes: %q", got)
	}
}

// Metadata written is metadata read, through GDAL's double escaping.
func TestMetadataRoundTrip(t *testing.T) {
	scale, offset := 0.1, -5.0
	s := Spec{
		Width: 16, Height: 16, Bands: 2, DataType: "int16", BlockSize: 16, NoData: -1,
		Metadata:        map[string]string{"A": "x & y", "b": "<tag>", "C": `"quoted"`, "TIFFTAG_SOFTWARE": "sw"},
		MetadataDomains: map[string]map[string]string{"DOM": {"K": "v"}},
		BandInfo: []BandInfo{
			{Description: "first", Unit: "m", Scale: &scale, Offset: &offset, Metadata: map[string]string{"BI": "1"}},
			{Description: "second & more"},
		},
	}
	f, _ := open(t, write(t, s, newRamp(t, 16, 16, 2, "int16")))
	img := f.Main()
	md := img.Metadata("")
	if md["A"] != "x & y" || md["b"] != "<tag>" || md["C"] != `"quoted"` || md["TIFFTAG_SOFTWARE"] != "sw" {
		t.Errorf("metadata %v", md)
	}
	if got := img.Metadata("DOM"); got["K"] != "v" {
		t.Errorf("domain %v", got)
	}
	if v, ok := img.Scale(0); !ok || v != scale {
		t.Errorf("scale %v %v", v, ok)
	}
	if v, ok := img.Offset(0); !ok || v != offset {
		t.Errorf("offset %v %v", v, ok)
	}
	if img.Unit(0) != "m" || img.Description(0) != "first" || img.Description(1) != "second & more" {
		t.Errorf("%q %q %q", img.Unit(0), img.Description(0), img.Description(1))
	}
	if got := img.BandMetadata(0, ""); got["BI"] != "1" || len(got) != 1 {
		t.Errorf("band metadata %v", got)
	}
}

func TestGeorefVariants(t *testing.T) {
	gt := [6]float64{500000, 10, 0, 4000000, 0, -10}
	s := Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16, EPSG: 32610, Transform: gt}
	f, _ := open(t, write(t, s, newRamp(t, 16, 16, 1, "uint8")))
	if got, ok := f.Main().Transform(); !ok || got != gt {
		t.Errorf("transform %v", got)
	}
	if code, ok := f.Main().EPSG(); !ok || code != 32610 {
		t.Errorf("EPSG %d", code)
	}

	// A rotation takes a matrix.
	s.Transform = [6]float64{500000, 10, 3, 4000000, -2, -10}
	f, _ = open(t, write(t, s, newRamp(t, 16, 16, 1, "uint8")))
	if got, _ := f.Main().Transform(); got != s.Transform {
		t.Errorf("rotated %v", got)
	}
	if _, ok := f.Main().Tag(geotiff.TagModelTransformation); !ok {
		t.Error("no matrix")
	}

	// Pixel-is-point moves the tiepoint, and reading moves it back.
	s.Transform = gt
	s.PixelIsPoint = true
	f, _ = open(t, write(t, s, newRamp(t, 16, 16, 1, "uint8")))
	if !f.Main().PixelIsPoint() {
		t.Error("not PixelIsPoint")
	}
	if got, _ := f.Main().Transform(); got != gt {
		t.Errorf("point %v", got)
	}

	// GeoTIFF 1.1 and hand-made keys.
	s.PixelIsPoint = false
	s.GeoTIFFVersion = "1.1"
	f, _ = open(t, write(t, s, newRamp(t, 16, 16, 1, "uint8")))
	if d := f.Main().GeoKeys(); d == nil || d.Minor != 1 {
		t.Errorf("keys %+v", d)
	}
	s.GeoTIFFVersion, s.EPSG = "", 0
	s.GeoKeys = &geokeys.Directory{Version: 1, Revision: 1, Keys: []geokeys.Key{
		{ID: geokeys.GTModelType, Short: []uint16{geokeys.ModelProjected}},
		{ID: geokeys.GTCitation, ASCII: "my CRS", IsASCII: true},
		{ID: geokeys.ProjectedCRS, Short: []uint16{geokeys.UserDefined}},
	}}
	f, _ = open(t, write(t, s, newRamp(t, 16, 16, 1, "uint8")))
	if v, _ := f.Main().GeoKeys().ASCII(geokeys.GTCitation); v != "my CRS" {
		t.Errorf("citation %q", v)
	}
	if _, ok := f.Main().EPSG(); ok {
		t.Error("user-defined CRS with a code")
	}
}

// With one band and a vertical CRS, the scale and offset are the Z values of
// ModelPixelScale and ModelTiepoint, as in GDAL's files. Where GDAL would not find
// them there, they are in its metadata. They read back, and a copy is the same file.
func TestScaleWithVerticalCRS(t *testing.T) {
	scale, offset, zero, inf := 0.1, -5.0, 0.0, math.Inf(1)
	userKeys := func(vertical, datum uint16) *geokeys.Directory {
		return &geokeys.Directory{Version: 1, Revision: 1, Minor: 1, Keys: []geokeys.Key{
			{ID: geokeys.GTModelType, Short: []uint16{geokeys.ModelGeographic}},
			{ID: geokeys.GTRasterType, Short: []uint16{geokeys.RasterPixelIsArea}},
			{ID: geokeys.GeodeticCRS, Short: []uint16{4326}},
			{ID: geokeys.VerticalCRS, Short: []uint16{vertical}},
			{ID: geokeys.VerticalDatum, Short: []uint16{datum}},
		}}
	}
	for name, c := range map[string]struct {
		edit func(*Spec)
		z    []float64 // of ModelPixelScale and ModelTiepoint
	}{
		"a known vertical CRS":  {func(*Spec) {}, []float64{0.1, -5}},
		"a user-defined one":    {func(s *Spec) { s.GeoKeys = userKeys(geokeys.UserDefined, 5171) }, []float64{0.1, -5}},
		"no scale":              {func(s *Spec) { s.BandInfo[0].Scale = nil }, []float64{1, -5}},
		"neither":               {func(s *Spec) { s.BandInfo = nil }, []float64{1, 0}},
		"no vertical CRS":       {func(s *Spec) { s.EPSG = 4326 }, []float64{0, 0}},
		"a 3-D CRS":             {func(s *Spec) { s.EPSG = 4979 }, []float64{0, 0}},
		"an ellipsoid":          {func(s *Spec) { s.GeoKeys = userKeys(geokeys.UserDefined, 6030) }, []float64{0, 0}},
		"an unknown code":       {func(s *Spec) { s.GeoKeys = userKeys(1234, 5171) }, []float64{0, 0}},
		"an engineering CRS":    {func(s *Spec) { s.GeoKeys = userKeys(5800, 5171) }, []float64{0, 0}},
		"GeoTIFF 1.0":           {func(s *Spec) { s.GeoTIFFVersion = "1.0" }, []float64{0, 0}},
		"two bands":             {func(s *Spec) { s.Bands, s.BandInfo = 2, append(s.BandInfo, BandInfo{}) }, []float64{0, 0}},
		"a scale of 0":          {func(s *Spec) { s.BandInfo[0].Scale = &zero }, []float64{0, 0}},
		"an infinite offset":    {func(s *Spec) { s.BandInfo[0].Offset = &inf }, []float64{0, 0}},
		"a rotation, no Z tags": {func(s *Spec) { s.Transform[2] = 0.01 }, nil},
	} {
		s := Spec{
			Width: 16, Height: 16, Bands: 1, DataType: "int16", BlockSize: 16,
			EPSG: 9707, GeoTIFFVersion: "1.1", Transform: [6]float64{10, 0.01, 0, 50, 0, -0.01}, // WGS 84 with EGM96 heights
			BandInfo: []BandInfo{{Scale: &scale, Offset: &offset}},
		}
		c.edit(&s)
		data := write(t, s, newRamp(t, 16, 16, s.Bands, "int16"))
		f, _ := open(t, data)
		img := f.Main()
		var z []float64
		if tag, ok := img.Tag(geotiff.TagModelPixelScale); ok {
			tie, _ := img.Tag(geotiff.TagModelTiepoint)
			z = []float64{tag.Floats()[2], tie.Floats()[5]}
		}
		if !slices.Equal(z, c.z) {
			t.Errorf("%s: Z values %v, want %v", name, z, c.z)
		}
		inZ := c.z != nil && c.z[0] != 0
		if got := bytes.Contains(data, []byte(`role="scale"`)); got == inZ {
			t.Errorf("%s: an item for the scale: %v", name, got)
		}
		wantScale, wantOffset := s.scaleOffset(0)
		gotScale, _ := img.Scale(0)
		if gotOffset, _ := img.Offset(0); gotScale != wantScale || gotOffset != wantOffset {
			t.Errorf("%s: scale %v and offset %v, want %v and %v", name, gotScale, gotOffset, wantScale, wantOffset)
		}

		again, err := SpecFromImage(img)
		if err != nil {
			t.Fatal(err)
		}
		again.BlockSize = 16
		if !bytes.Equal(write(t, again, NewImageSource(img)), data) {
			t.Errorf("%s: a copy differs", name)
		}
	}
}

// A file reads back with the transform and the raster type its Spec gave, whatever
// its keys say and whether or not it has a CRS.
func TestPointRastersKeepTheirTransform(t *testing.T) {
	pointKeys := func() *geokeys.Directory {
		return &geokeys.Directory{Version: 1, Revision: 1, Keys: []geokeys.Key{
			{ID: geokeys.GTRasterType, Short: []uint16{geokeys.RasterPixelIsPoint}},
		}}
	}
	for name, edit := range map[string]func(*Spec){
		"flag, no CRS": func(s *Spec) { s.PixelIsPoint = true },
		"flag, keys without a raster type": func(s *Spec) {
			s.PixelIsPoint = true
			s.GeoKeys = &geokeys.Directory{Version: 1, Revision: 1, Keys: []geokeys.Key{
				{ID: geokeys.GTCitation, ASCII: "my CRS", IsASCII: true},
			}}
		},
		"flag, EPSG":          func(s *Spec) { s.PixelIsPoint, s.EPSG = true, 32610 },
		"flag and point keys": func(s *Spec) { s.PixelIsPoint, s.GeoKeys = true, pointKeys() },
		"point keys, no flag": func(s *Spec) { s.GeoKeys = pointKeys() },
		"EPSG, no flag":       func(s *Spec) { s.EPSG = 32610 },
	} {
		for _, gt := range [][6]float64{{100, 10, 0, 200, 0, -10}, {100, 10, 2, 200, 4, -10}} {
			s := Spec{Width: 32, Height: 32, Bands: 1, DataType: "uint8", BlockSize: 128, Transform: gt}
			edit(&s)
			var keys []geokeys.Key
			if s.GeoKeys != nil {
				keys = slices.Clone(s.GeoKeys.Keys)
			}
			f, _ := open(t, write(t, s, newRamp(t, 32, 32, 1, "uint8")))
			if got, ok := f.Main().Transform(); !ok || got != gt {
				t.Errorf("%s: wrote %v, read %v", name, gt, got)
			}
			if got := f.Main().PixelIsPoint(); got != s.PixelIsPoint {
				t.Errorf("%s, %v: reads as point %t", name, gt, got)
			}
			if s.GeoKeys != nil && !reflect.DeepEqual(s.GeoKeys.Keys, keys) {
				t.Errorf("%s: the Spec's own keys are now %+v", name, s.GeoKeys.Keys)
			}
		}
	}

	// GDAL's directory for a point raster without a CRS: one key, in a 1.0 header.
	s := Spec{Width: 32, Height: 32, Bands: 1, DataType: "uint8", GeoTIFFVersion: "1.1", PixelIsPoint: true}
	f, _ := open(t, write(t, s, newRamp(t, 32, 32, 1, "uint8")))
	if d := f.Main().GeoKeys(); d == nil || d.Minor != 0 || len(d.Keys) != 1 {
		t.Errorf("keys %+v", d)
	}
}

func TestMaskRoundTrip(t *testing.T) {
	src := newRamp(t, 300, 200, 1, "uint8")
	src.levels = []Size{{150, 100}}
	data := write(t, Spec{Width: 300, Height: 200, Bands: 1, DataType: "uint8", BlockSize: 64, Mask: true}, src)
	f, st := open(t, data)
	img := f.Main()
	if img.Mask() == nil || len(img.Overviews()) != 1 || img.Overviews()[0].Mask() == nil {
		t.Fatalf("mask %v, %d overviews", img.Mask(), len(img.Overviews()))
	}
	if f.Structural()["MASK_INTERLEAVED_WITH_IMAGERY"] != "YES" {
		t.Errorf("ghost %v", f.Structural())
	}
	nd, err := img.Mask().Read(context.Background(), geotiff.Window{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := src.ReadMask(context.Background(), 0, geotiff.Window{Width: 300, Height: 200})
	if !bytes.Equal(nd.Data, want.Data) {
		t.Error("mask differs")
	}
	r, err := Validate(context.Background(), st, "f.tif", &ValidateOptions{Full: true})
	if err != nil || !r.Valid() {
		t.Errorf("validate: %v %+v", err, r)
	}
}

// pixels is a Source with one array and one mask, whatever window it is asked for.
type pixels struct {
	fixedSource
	mask []byte
}

func (p pixels) ReadMask(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	return &zarr.NDArray{Shape: []uint64{uint64(w.Height), uint64(w.Width)}, DataType: maskType, Data: p.mask}, nil
}

// samples encodes values in a data type.
func samples(dt string, values ...float64) []byte {
	var out []byte
	le := binary.LittleEndian
	for _, v := range values {
		switch dt {
		case "uint8":
			out = append(out, byte(v))
		case "uint16":
			out = le.AppendUint16(out, uint16(v))
		case "int16":
			out = le.AppendUint16(out, uint16(int16(v)))
		case "float32":
			out = le.AppendUint32(out, math.Float32bits(float32(v)))
		}
	}
	return out
}

// What an average and a mode of 2 x 2 pixels leave out where the image has an alpha band.
// Every answer is what the COG drivers of GDAL 3.12.2 and 3.13.3 give for the same image.
func TestOverviewsWithAlpha(t *testing.T) {
	nan := math.NaN()
	grey := []float64{100, 20, 30, 40}
	alpha := []float64{200, 0, 100, 0}
	plain := []BandInfo{{ColorInterp: "Gray"}, {ColorInterp: "Undefined"}, {ColorInterp: "Undefined"}, {ColorInterp: "Undefined"}}
	rgb := geotiff.PhotometricRGB
	for _, c := range []struct {
		name          string
		spec          Spec
		mask          []byte
		bands         [][]float64
		average, mode []float64
	}{
		// A nodata value goes before an alpha band, which is then its own mask.
		{"nodata, uint8", Spec{DataType: "uint8", NoData: 0, Photometric: rgb}, nil,
			[][]float64{{100, 0, 0, 0}, {0, 100, 0, 0}, {0, 0, 0, 100}, {255, 255, 255, 255}}, []float64{100, 100, 100, 255}, []float64{100, 100, 100, 255}},
		{"nodata, uint16", Spec{DataType: "uint16", NoData: 7, ExtraSamples: []uint16{2}}, nil,
			[][]float64{{7, 10, 20, 30}, {600, 0, 200, 0}}, []float64{20, 400}, []float64{10, 600}},
		// An alpha band can be any band of any type. What is 0 as a byte is invalid.
		{"nodata, int16", Spec{DataType: "int16", NoData: -1, ExtraSamples: []uint16{2, 0}}, nil,
			[][]float64{{-1, 10, 20, 30}, {-5, 0, 100, 300}, {-1, -1, 4, 8}}, []float64{20, 200, 6}, []float64{10, 100, 4}},
		{"nodata, float32", Spec{DataType: "float32", NoData: nan, ExtraSamples: []uint16{1}}, nil,
			[][]float64{{nan, 1, 2, 6}, {0.25, 0.5, 1, nan}}, []float64{3, 0.75}, []float64{1, 0.5}},
		// A mask goes first too.
		{"mask", Spec{DataType: "uint8", Mask: true, Photometric: rgb}, []byte{255, 255, 0, 0},
			[][]float64{grey, grey, grey, alpha}, []float64{60, 60, 60, 150}, []float64{100, 100, 100, 0}},
		// Without either, or with a value the type can't hold, the alpha band is the mask.
		{"alpha alone", Spec{DataType: "uint8", Photometric: rgb}, nil,
			[][]float64{grey, grey, grey, alpha}, []float64{65, 65, 65, 150}, []float64{100, 100, 100, 0}},
		{"nodata out of range", Spec{DataType: "uint16", NoData: 70000, ExtraSamples: []uint16{2}}, nil,
			[][]float64{grey, alpha}, []float64{65, 150}, []float64{100, 200}},
		{"alpha alone, float32", Spec{DataType: "float32", ExtraSamples: []uint16{2}}, nil,
			[][]float64{grey, {1, 0, 0, 1}}, []float64{47.5, 0.5}, []float64{100, 0}},
		// GDAL writes four plain bands of uint8 as RGB with an alpha band, and corrects
		// that in the colour interpretation.
		{"four plain bands", Spec{DataType: "uint8", BandInfo: plain}, nil,
			[][]float64{grey, grey, grey, alpha}, []float64{48, 48, 48, 75}, []float64{100, 100, 100, 0}},
		{"four plain bands, nodata", Spec{DataType: "uint8", NoData: 20, BandInfo: plain}, nil,
			[][]float64{grey, grey, grey, {200, 0, 100, 20}}, []float64{57, 57, 57, 100}, []float64{100, 100, 100, 200}},
	} {
		for _, method := range []Resampling{Average, Mode} {
			want := samples(c.spec.DataType, c.average...)
			if method == Mode {
				want = samples(c.spec.DataType, c.mode...)
			}
			for _, interleave := range []Interleave{Pixel, Band} {
				if c.spec.Mask && interleave == Band {
					continue
				}
				s := c.spec
				s.Width, s.Height, s.Bands, s.BlockSize, s.Interleave = 2, 2, len(c.bands), 16, interleave
				s.Overviews = Overviews{Resampling: method, Count: 1}
				var data []byte
				for _, b := range c.bands {
					data = append(data, samples(s.DataType, b...)...)
				}
				nd := &zarr.NDArray{Shape: []uint64{uint64(s.Bands), 2, 2}, DataType: zarr.MustDataType(s.DataType), Data: data}
				f, _ := open(t, write(t, s, pixels{fixedSource{nd}, c.mask}))
				got, err := f.Main().Overviews()[0].Read(context.Background(), geotiff.Window{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.Data, want) {
					t.Errorf("%s, %s, %s: got % x, want % x", c.name, method, interleave, got.Data, want)
				}
			}
		}
	}
}

// Temporary objects go away, whether the write succeeds or fails.
func TestTempStoreCleanup(t *testing.T) {
	ctx := context.Background()
	temp := zarr.NewMemoryStore()
	s := Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint16", BlockSize: 64, Compress: None,
		Overviews: Overviews{Resampling: Average, Temp: temp, TempPrefix: "tmp/x", TempSegment: 4096}}
	var out Buffer
	if err := Write(ctx, &out, s, newRamp(t, 1000, 700, 1, "uint16")); err != nil {
		t.Fatal(err)
	}
	keys, _ := temp.List(ctx, "")
	if len(keys) != 0 {
		t.Errorf("%d temporary objects left", len(keys))
	}

	bad := failingSource{newRamp(t, 1000, 700, 1, "uint16"), 3}
	if err := Write(ctx, &Buffer{}, s, &bad); err == nil {
		t.Fatal("no error from a failing source")
	}
	keys, _ = temp.List(ctx, "")
	if len(keys) != 0 {
		t.Errorf("%d temporary objects left after a failure", len(keys))
	}
}

// flat is a Source whose every pixel has one value.
type flat byte

func (flat) Levels() []Size { return nil }

func (v flat) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	return &zarr.NDArray{
		Shape:    []uint64{1, uint64(w.Height), uint64(w.Width)},
		DataType: maskType,
		Data:     bytes.Repeat([]byte{byte(v)}, w.Width*w.Height),
	}, nil
}

// held is a Buffer whose first write waits. Write builds its overviews before it
// writes anything, so two held writes both have theirs in the temporary store.
type held struct {
	Buffer
	once             sync.Once
	started, release chan struct{}
}

func (o *held) Write(p []byte) (int, error) {
	o.once.Do(func() { close(o.started); <-o.release })
	return o.Buffer.Write(p)
}

// Writes that share Overviews.Temp, and a prefix in it, keep their own overviews
// and leave the store holding what it held before them.
func TestWritesShareATempStore(t *testing.T) {
	ctx := t.Context()
	for _, prefix := range []string{"", "shared/tmp"} {
		temp := zarr.NewMemoryStore()
		theirs := cmp.Or(prefix, "geotiff-cog-tmp") + "/1/0/000000"
		if err := temp.Set(ctx, theirs, []byte("not ours")); err != nil {
			t.Fatal(err)
		}
		spec := Spec{Width: 256, Height: 256, Bands: 1, DataType: "uint8", BlockSize: 128,
			Compress: None, Overviews: Overviews{Resampling: Nearest, Temp: temp, TempPrefix: prefix}}
		values := []byte{7, 9}
		outs := make([]*held, len(values))
		errs := make([]chan error, len(values))
		for i, v := range values {
			outs[i] = &held{started: make(chan struct{}), release: make(chan struct{})}
			errs[i] = make(chan error, 1)
			go func() { errs[i] <- Write(ctx, outs[i], spec, flat(v)) }()
			select {
			case <-outs[i].started:
			case err := <-errs[i]:
				t.Fatalf("the write of %d ended before its first byte: %v", v, err)
			}
		}
		keys, err := temp.List(ctx, cmp.Or(prefix, "geotiff-cog-tmp"))
		if err != nil || len(keys) != 3 {
			t.Errorf("prefix %q: both writes waiting, the store holds %q (%v)", prefix, keys, err)
		}
		for i, v := range values {
			close(outs[i].release)
			if err := <-errs[i]; err != nil {
				t.Errorf("the write of %d: %v", v, err)
				continue
			}
			f, _ := open(t, outs[i].Bytes())
			for _, img := range f.AllImages() {
				nd, err := img.Read(ctx, geotiff.Window{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Count(nd.Data, []byte{v}) != len(nd.Data) {
					t.Errorf("prefix %q: the file of %d holds %d in IFD %d", prefix, v, nd.Data[0], img.Index())
				}
			}
		}
		keys, err = temp.List(ctx, "")
		if err != nil || len(keys) != 1 || keys[0] != theirs {
			t.Errorf("prefix %q: the store holds %q (%v)", prefix, keys, err)
		}
		if got, _, err := temp.Get(ctx, theirs, zarr.ByteRange{}); err != nil || string(got) != "not ours" {
			t.Errorf("prefix %q: the store's own object is now %q (%v)", prefix, got, err)
		}
	}
}

type failingSource struct {
	*ramp
	left int
}

func (f *failingSource) Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	if f.left == 0 {
		return nil, errors.New("the source failed")
	}
	f.left--
	return f.ramp.Read(ctx, level, w)
}

// Writing reads one row of tiles at a time, or fewer with ReadTiles.
func TestBoundedReads(t *testing.T) {
	src := newRamp(t, 4096, 1024, 1, "uint8")
	s := Spec{Width: 4096, Height: 1024, Bands: 1, DataType: "uint8", BlockSize: 256, Overviews: Overviews{Mode: OverviewsNone}}
	write(t, s, src)
	if got, want := src.maxRead.Load(), int64(4096*256); got != want {
		t.Errorf("largest read %d, want a row of tiles, %d", got, want)
	}
	src = newRamp(t, 4096, 1024, 1, "uint8")
	s.ReadTiles = 2
	data := write(t, s, src)
	if got, want := src.maxRead.Load(), int64(512*256); got != want {
		t.Errorf("largest read %d, want %d", got, want)
	}
	f, _ := open(t, data)
	nd, err := f.Main().Read(context.Background(), geotiff.Window{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := src.Read(context.Background(), 0, geotiff.Window{Width: 4096, Height: 1024})
	if !bytes.Equal(nd.Data, want.Data) {
		t.Error("pixels differ with ReadTiles")
	}

	// Building overviews keeps to the limit too, and builds the same file.
	s = Spec{Width: 4000, Height: 600, Bands: 2, DataType: "uint16", BlockSize: 256, Mask: true,
		Overviews: Overviews{Resampling: Average}}
	whole := write(t, s, newRamp(t, 4000, 600, 2, "uint16"))
	src = newRamp(t, 4000, 600, 2, "uint16")
	s.ReadTiles = 2
	if !bytes.Equal(write(t, s, src), whole) {
		t.Error("the file differs with ReadTiles")
	}
	if got, limit := src.maxRead.Load(), int64(2*256*256*2*2); got > limit {
		t.Errorf("largest read %d while building overviews, over %d", got, limit)
	}
}

// Supplied overviews are read, smallest first, and never built.
func TestSuppliedOverviews(t *testing.T) {
	src := newRamp(t, 1000, 700, 1, "uint8")
	src.levels = []Size{{500, 350}, {250, 175}}
	f, st := open(t, write(t, Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8", BlockSize: 256}, src))
	ovs := f.Main().Overviews()
	if len(ovs) != 2 || ovs[0].Width() != 500 || ovs[1].Width() != 250 {
		t.Fatalf("overviews %d", len(ovs))
	}
	nd, err := ovs[1].Read(context.Background(), geotiff.Window{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := src.Read(context.Background(), 2, geotiff.Window{Width: 250, Height: 175})
	if !bytes.Equal(nd.Data, want.Data) {
		t.Error("overview pixels differ")
	}
	r, err := Validate(context.Background(), st, "f.tif", &ValidateOptions{Full: true})
	if err != nil || !r.Valid() || len(r.Warnings) != 0 {
		t.Errorf("validate: %v %+v", err, r)
	}

	// Levels out of order are refused.
	src.levels = []Size{{250, 175}, {500, 350}}
	if err := Write(context.Background(), &Buffer{}, Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8"}, src); !errors.Is(err, ErrSpec) {
		t.Errorf("got %v", err)
	}
}

// shortPyramid supplies the first levels of an image's overviews, as a source with
// a short pyramid does, and counts the pixels read of each level.
type shortPyramid struct {
	*ImageSource
	levels int
	mu     sync.Mutex
	pixels map[int]int
}

func (s *shortPyramid) Levels() []Size { return s.ImageSource.Levels()[:s.levels] }

func (s *shortPyramid) count(level int, w geotiff.Window) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pixels[level] += w.Width * w.Height
}

func (s *shortPyramid) Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	s.count(level, w)
	return s.ImageSource.Read(ctx, level, w)
}

func (s *shortPyramid) ReadBand(ctx context.Context, level, band int, w geotiff.Window) (*zarr.NDArray, error) {
	if band == 0 {
		s.count(level, w)
	}
	return s.ImageSource.ReadBand(ctx, level, band, w)
}

// Complete builds the levels below the smallest supplied one from that level. Given
// the first levels of a file whose overviews were all built, it writes that file
// again, and it reads full resolution only to write it.
func TestCompleteOverviews(t *testing.T) {
	for _, s := range []Spec{
		{Width: 500, Height: 300, Bands: 1, DataType: "uint8", BlockSize: 64,
			Overviews: Overviews{Resampling: Average}},
		{Width: 500, Height: 300, Bands: 3, DataType: "uint16", BlockSize: 64,
			Mask: true, Overviews: Overviews{Resampling: Average}},
		{Width: 500, Height: 300, Bands: 3, DataType: "int16", BlockSize: 64, Interleave: Band,
			Overviews: Overviews{Resampling: Nearest}},
		// Overview tiles are 128 pixels here, and the reads are of 2 tiles.
		{Width: 500, Height: 300, Bands: 2, DataType: "float32", BlockSize: 32, ReadTiles: 2,
			NoData: math.NaN(), Overviews: Overviews{Resampling: Mode}},
	} {
		all := s
		all.Overviews.Mode = OverviewsIgnoreExisting
		want := write(t, all, newRamp(t, s.Width, s.Height, s.Bands, s.DataType))
		f, _ := open(t, want)
		ovs := f.Main().Overviews()
		if last := ovs[len(ovs)-1]; last.Width() > s.BlockSize || last.Height() > s.BlockSize {
			t.Fatalf("the smallest built overview is %d x %d", last.Width(), last.Height())
		}
		name := fmt.Sprintf("%d bands of %s", s.Bands, s.DataType)
		for supplied := 1; supplied < len(ovs); supplied++ {
			src := &shortPyramid{ImageSource: NewImageSource(f.Main()), levels: supplied, pixels: map[int]int{}}
			s.Overviews.Complete = true
			if got := write(t, s, src); !bytes.Equal(got, want) {
				t.Errorf("%s, %d levels supplied: the file differs from the one with every level built", name, supplied)
			}
			for level, img := range append([]*geotiff.Image{f.Main()}, ovs...) {
				var reads int
				switch {
				case level == 0:
					reads = 1
				case level == supplied:
					reads = 2 // to build the levels below it, and to write it
				case level < supplied:
					reads = 1
				}
				if got := src.pixels[level]; got != reads*img.Width()*img.Height() {
					t.Errorf("%s, %d levels supplied: level %d read %d pixels, wanted %d times its %d", name, supplied, level, got, reads, img.Width()*img.Height())
				}
			}
		}
	}
}

// Complete needs Resampling only when there is a level to build, and builds as many
// as Count says.
func TestCompleteOverviewsOptions(t *testing.T) {
	ctx := context.Background()
	src := newRamp(t, 1000, 700, 1, "uint8")
	src.levels = []Size{{500, 350}}
	s := Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8", BlockSize: 128, Overviews: Overviews{Complete: true}}
	if err := Write(ctx, &Buffer{}, s, src); !errors.Is(err, ErrSpec) {
		t.Errorf("no resampling: %v", err)
	}
	sizes := func(s Spec) []Size {
		f, _ := open(t, write(t, s, src))
		var out []Size
		for _, ov := range f.Main().Overviews() {
			out = append(out, Size{ov.Width(), ov.Height()})
		}
		return out
	}
	for _, c := range []struct {
		mode   OverviewMode
		count  int
		levels []Size
		want   []Size
	}{
		{OverviewsAuto, 0, []Size{{500, 350}}, []Size{{500, 350}, {250, 175}, {125, 87}}},
		{OverviewsAuto, 1, []Size{{500, 350}}, []Size{{500, 350}, {250, 175}}},
		{OverviewsForceExisting, 0, []Size{{500, 350}}, []Size{{500, 350}, {250, 175}, {125, 87}}},
		{OverviewsForceExisting, 0, nil, nil},
		{OverviewsNone, 0, []Size{{500, 350}}, nil},
		// The smallest supplied level fits in a tile: nothing is built.
		{OverviewsAuto, 0, []Size{{500, 350}, {120, 80}}, []Size{{500, 350}, {120, 80}}},
	} {
		src.levels = c.levels
		s := Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8", BlockSize: 128,
			Overviews: Overviews{Mode: c.mode, Count: c.count, Complete: true, Resampling: Average}}
		if got := sizes(s); !slices.Equal(got, c.want) {
			t.Errorf("%s, count %d, supplied %v: overviews %v, wanted %v", c.mode, c.count, c.levels, got, c.want)
		}
	}
	// Without resampling, when nothing is built.
	src.levels = []Size{{500, 350}, {120, 80}}
	s.Overviews.Resampling = ""
	if err := Write(ctx, &Buffer{}, s, src); err != nil {
		t.Errorf("nothing to build: %v", err)
	}
}

// Reads of every type and codec come back as they went in, in both interleaves.
func TestRoundTripAllTypes(t *testing.T) {
	ctx := context.Background()
	for _, dt := range []string{"int8", "uint8", "int16", "uint16", "int32", "uint32", "int64", "uint64", "float32", "float64"} {
		for _, comp := range []Compression{None, LZW, Deflate, PackBits, ZSTD, LZMA} {
			for _, il := range []Interleave{Pixel, Band} {
				preds := []Predictor{NoPredictor}
				if comp == LZW || comp == Deflate || comp == ZSTD {
					preds = append(preds, AutoPredictor)
				}
				for _, pred := range preds {
					src := newRamp(t, 70, 50, 3, dt)
					s := Spec{Width: 70, Height: 50, Bands: 3, DataType: dt, BlockSize: 32, Compress: comp, Predictor: pred, Interleave: il, Overviews: Overviews{Resampling: Nearest}}
					f, st := open(t, write(t, s, src))
					nd, err := f.Main().Read(ctx, geotiff.Window{}, nil)
					if err != nil {
						t.Fatalf("%s %s %s %s: %v", dt, comp, il, pred, err)
					}
					want, _ := src.Read(ctx, 0, geotiff.Window{Width: 70, Height: 50})
					if !bytes.Equal(nd.Data, want.Data) {
						t.Errorf("%s %s %s %s: pixels differ", dt, comp, il, pred)
					}
					r, err := Validate(ctx, st, "f.tif", &ValidateOptions{Full: true})
					if err != nil || !r.Valid() {
						t.Errorf("%s %s %s %s: validate: %v %+v", dt, comp, il, pred, err, r)
					}
				}
			}
		}
	}
}

func TestNoDataForms(t *testing.T) {
	for _, c := range []struct {
		in   any
		want string
	}{
		{nil, ""},
		{math.NaN(), "nan"},
		{math.Inf(1), "inf"},
		{math.Inf(-1), "-inf"},
		{-9999.0, "-9999"},
		{-9999.5, "-9999.5"},
		{0.1, "0.10000000000000001"},
		{1e300, "1.0000000000000001e+300"},
		{float32(1.5), "1.5"},
		{7, "7"},
		{int64(-9007199254740993), "-9007199254740993"},
		{uint64(math.MaxUint64), "18446744073709551615"},
	} {
		got, err := noDataText(c.in)
		if err != nil || got != c.want {
			t.Errorf("%v: %q %v, want %q", c.in, got, err, c.want)
		}
	}
	if _, err := noDataText("x"); err == nil {
		t.Error("no error for a string")
	}
}

func TestFileOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out.tif")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	src := newRamp(t, 100, 100, 1, "uint8")
	spec := Spec{Width: 100, Height: 100, Bands: 1, DataType: "uint8", BlockSize: 32, Overviews: Overviews{Resampling: Nearest}}
	if err := Write(context.Background(), NewFileOutput(f), spec, src); err != nil {
		t.Fatal(err)
	}
	f.Close()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := write(t, spec, src); !bytes.Equal(got, want) {
		t.Error("the file differs from the buffer")
	}
	o := NewFileOutput(f)
	if err := o.PatchStart(0, []byte{1}); err == nil {
		t.Error("no error patching past the end")
	}
}

// An Output that fails stops the write.
func TestFailingOutput(t *testing.T) {
	src := newRamp(t, 64, 64, 1, "uint8")
	spec := Spec{Width: 64, Height: 64, Bands: 1, DataType: "uint8", BlockSize: 16, Overviews: Overviews{Mode: OverviewsNone}}
	for _, limit := range []int{0, 100, 1000} {
		if err := Write(context.Background(), &limitOutput{left: limit}, spec, src); err == nil {
			t.Errorf("limit %d: no error", limit)
		}
	}
	if err := Write(context.Background(), &patchFails{}, spec, src); err == nil {
		t.Error("no error from a failing patch")
	}
}

type limitOutput struct {
	Buffer
	left int
}

func (o *limitOutput) Write(b []byte) (int, error) {
	if len(b) > o.left {
		return 0, errors.New("full")
	}
	o.left -= len(b)
	return len(b), nil
}

type patchFails struct{ Buffer }

func (*patchFails) PatchStart(int, []byte) error { return errors.New("no patching") }

// Validate reports each problem with the script's own words; the corpus tests check
// that against GDAL, and this checks a few by construction.
func TestValidateFindings(t *testing.T) {
	ctx := context.Background()
	data := write(t, Spec{Width: 1000, Height: 700, Bands: 1, DataType: "uint8", BlockSize: 256, Overviews: Overviews{Mode: OverviewsNone}}, newRamp(t, 1000, 700, 1, "uint8"))
	_, st := open(t, data)
	r, err := Validate(ctx, st, "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Valid() || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "recommended to include internal overviews") {
		t.Errorf("no overviews: %+v", r)
	}

	// A broken leader.
	f, _ := open(t, data)
	off, _, err := f.Main().BlockInfo(ctx, 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	bad := bytes.Clone(data)
	bad[off-1] ^= 0xff
	st2 := zarr.NewMemoryStore()
	st2.Set(ctx, "f.tif", bad)
	r, err = Validate(ctx, st2, "f.tif", &ValidateOptions{Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.Valid() || !strings.Contains(r.Errors[0], "size in leader bytes") {
		t.Errorf("bad leader: %+v", r)
	}
	// The quick check doesn't read tiles.
	r, err = Validate(ctx, st2, "f.tif", nil)
	if err != nil || !r.Valid() {
		t.Errorf("quick check: %v %+v", err, r)
	}
	if r.HeadersSize() != off {
		t.Errorf("headers size %d, first tile at %d", r.HeadersSize(), off)
	}

	// A sidecar is found.
	st2.Set(ctx, "f.tif.ovr", []byte("x"))
	r, err = Validate(ctx, st2, "f.tif", nil)
	if err != nil || r.Valid() || !strings.Contains(r.Errors[0], "external .ovr") {
		t.Errorf("sidecar: %v %+v", err, r)
	}

	if _, err := Validate(ctx, zarr.NewMemoryStore(), "none", nil); !errors.Is(err, ErrNotGeoTIFF) {
		t.Errorf("missing file: %v", err)
	}
}

// countingStore counts the requests made of a store, and fails those that refuse
// matches.
type countingStore struct {
	zarr.Store
	requests atomic.Int64
	refuse   func(zarr.ByteRange) bool
}

func (s *countingStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.requests.Add(1)
	if s.refuse != nil && s.refuse(r) {
		return nil, false, fmt.Errorf("refused %v", r)
	}
	return s.Store.Get(ctx, key, r)
}

// farStore answers each request after a second, on the clock of a synctest bubble. So the
// seconds that pass say how many requests waited for one another.
type farStore struct{ countingStore }

func (s *farStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	time.Sleep(time.Second)
	return s.countingStore.Get(ctx, key, r)
}

// The quick check waits for what Open reads, and then asks for all the rest at the same
// time: the .ovr sidecar, and each image's block offsets if Open has not read them.
func TestQuickValidationRequests(t *testing.T) {
	for _, tc := range []struct {
		size     int
		requests int64
	}{
		{256, 2},
		{1024, 5}, // 4096 tiles: the offsets of three images are far from the start
	} {
		_, st := open(t, write(t, Spec{Width: tc.size, Height: tc.size, Bands: 1, DataType: "uint8", BlockSize: 16, Compress: None,
			Overviews: Overviews{Resampling: Nearest}}, newRamp(t, tc.size, tc.size, 1, "uint8")))
		for _, concurrency := range []int{1, 16} {
			synctest.Test(t, func(t *testing.T) {
				far := &farStore{countingStore{Store: st}}
				start := time.Now()
				r, err := Validate(t.Context(), far, "f.tif", &ValidateOptions{Open: &geotiff.Options{Concurrency: concurrency}})
				if err != nil || !r.Valid() {
					t.Fatalf("%v %+v", err, r)
				}
				seconds := int64(time.Since(start) / time.Second)
				want := int64(2)
				if concurrency == 1 {
					want = tc.requests
				}
				if n := far.requests.Load(); n != tc.requests || seconds != want {
					t.Errorf("%d pixels wide, concurrency %d: %d requests in %d seconds, want %d in %d", tc.size, concurrency, n, seconds, tc.requests, want)
				}
			})
		}
	}
}

// The full check reads a block's trailer and the leader after it in one request.
// Reading each by itself took 132 requests for the file of 64 tiles, and 348 for
// the one with overviews and a mask.
func TestFullValidationRequests(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		spec Spec
		// most is the most requests Validate may make: two for the quick check
		// (Open and the .ovr sidecar), the .msk sidecar if there is a mask, and
		// one more than there are blocks.
		most int64
	}{
		{"64 tiles", Spec{Width: 1024, Height: 1024, Bands: 1, DataType: "uint8", BlockSize: 128,
			Overviews: Overviews{Mode: OverviewsNone}}, 64 + 3},
		{"overviews and a mask", Spec{Width: 1024, Height: 1024, Bands: 1, DataType: "uint8", BlockSize: 128,
			Mask: true, Overviews: Overviews{Resampling: Nearest}}, 2*(64+16+4+1) + 4},
		{"three bands apart", Spec{Width: 1024, Height: 1024, Bands: 3, DataType: "uint8", BlockSize: 128,
			Interleave: Band, Overviews: Overviews{Resampling: Nearest}}, 3*(64+16+4+1) + 3},
	} {
		_, st := open(t, write(t, tc.spec, newRamp(t, 1024, 1024, tc.spec.Bands, "uint8")))
		var first *Report
		for _, concurrency := range []int{1, 8} {
			cs := &countingStore{Store: st}
			r, err := Validate(ctx, cs, "f.tif", &ValidateOptions{Full: true, Open: &geotiff.Options{Concurrency: concurrency}})
			if err != nil || !r.Valid() {
				t.Fatalf("%s: %v %+v", tc.name, err, r)
			}
			if got := cs.requests.Load(); got > tc.most {
				t.Errorf("%s, concurrency %d: %d requests, more than %d", tc.name, concurrency, got, tc.most)
			}
			if first == nil {
				first = r
			} else if !reflect.DeepEqual(r, first) {
				t.Errorf("%s: concurrency %d reports %+v, and 1 reports %+v", tc.name, concurrency, r, first)
			}
		}
	}
}

// The full check reports broken leaders and trailers in the script's order and
// words, whether the reads are merged or not, and a read that fails is an error
// after a few requests, not one for each block.
func TestFullValidationMessages(t *testing.T) {
	ctx := context.Background()
	s := Spec{Width: 1024, Height: 1024, Bands: 1, DataType: "uint8", BlockSize: 128,
		Mask: true, Overviews: Overviews{Resampling: Nearest}}
	data := write(t, s, newRamp(t, 1024, 1024, 1, "uint8"))
	f, _ := open(t, data)
	main, ov := f.Main(), f.Main().Overviews()[0]
	off, count, err := main.BlockInfo(ctx, 1, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	maskOff, maskCount, err := ov.Mask().BlockInfo(ctx, 0, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The high byte of a leader, and the last byte of a trailer.
	for _, i := range []int64{off - 1, off + count + 3, maskOff - 1, maskOff + maskCount + 3} {
		data[i] ^= 0xff
	}
	want := []string{
		fmt.Sprintf("Main resolution image: for block (1, 1), size in leader bytes is %d instead of %d", uint32(count)^0xff000000, count),
		"Main resolution image: for block (1, 1), trailer bytes are invalid",
		fmt.Sprintf("Mask band of overview 0: for block (0, 1), size in leader bytes is %d instead of %d", uint32(maskCount)^0xff000000, maskCount),
		"Mask band of overview 0: for block (0, 1), trailer bytes are invalid",
	}
	st := zarr.NewMemoryStore()
	st.Set(ctx, "f.tif", data)
	quick, err := Validate(ctx, st, "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Refusing the merged reads, with concurrency 1, stops the prefetch at the
	// first, and the check reads the leaders and trailers one by one, as before.
	merged := func(r zarr.ByteRange) bool {
		return r.Offset >= quick.HeadersSize()-4 && r.Length != 4 && r.Length != 8
	}
	for _, c := range []struct {
		name        string
		concurrency int
		refuse      func(zarr.ByteRange) bool
	}{
		{"merged", 1, nil},
		{"merged, concurrently", 8, nil},
		{"one at a time", 1, merged},
	} {
		r, err := Validate(ctx, &countingStore{Store: st, refuse: c.refuse}, "f.tif",
			&ValidateOptions{Full: true, Open: &geotiff.Options{Concurrency: c.concurrency}})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !slices.Equal(r.Errors, want) {
			t.Errorf("%s: errors\n%s\nwant\n%s", c.name, strings.Join(r.Errors, "\n"), strings.Join(want, "\n"))
		}
	}

	// A store that fails every read of the imagery costs one failed request for
	// each request in flight, and the check's own.
	for _, concurrency := range []int{1, 8} {
		cs := &countingStore{Store: st, refuse: func(r zarr.ByteRange) bool { return r.Offset >= quick.HeadersSize()-4 }}
		if _, err := Validate(ctx, cs, "f.tif", &ValidateOptions{Full: true, Open: &geotiff.Options{Concurrency: concurrency}}); err == nil {
			t.Errorf("concurrency %d: no error", concurrency)
		}
		if got, most := cs.requests.Load(), int64(5+concurrency+1); got > most {
			t.Errorf("concurrency %d: %d requests, more than %d", concurrency, got, most)
		}
	}
}

// Each band of a band-interleaved image has tiles of its own, and the full check looks at
// all of them.
func TestFullValidationOfEveryBand(t *testing.T) {
	ctx := context.Background()
	const bands = 3
	s := Spec{Width: 96, Height: 96, Bands: bands, DataType: "uint8", BlockSize: 32, Interleave: Band,
		Overviews: Overviews{Resampling: Nearest, Count: 1}}
	good := write(t, s, newRamp(t, 96, 96, bands, "uint8"))
	validate := func(data []byte) (*Report, error) {
		st := zarr.NewMemoryStore()
		st.Set(ctx, "f.tif", data)
		return Validate(ctx, st, "f.tif", &ValidateOptions{Full: true})
	}
	if r, err := validate(good); err != nil || !r.Valid() {
		t.Fatalf("the intact file: %v %+v", err, r)
	}
	f, _ := open(t, good)
	for band := range bands {
		for name, img := range map[string]*geotiff.Image{"main resolution image": f.Main(), "overview 0": f.Main().Overviews()[0]} {
			off, size, err := img.BlockInfo(ctx, 0, 0, band)
			if err != nil {
				t.Fatal(err)
			}
			bad := bytes.Clone(good)
			bad[off-1] ^= 0xff    // the high byte of the leader
			bad[off+size] ^= 0xff // the first byte of the trailer
			r, err := validate(bad)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{
				fmt.Sprintf("Band %d of %s: for block (0, 0), size in leader bytes is %d instead of %d", band+1, name, uint32(size)^0xff000000, size),
				fmt.Sprintf("Band %d of %s: for block (0, 0), trailer bytes are invalid", band+1, name),
			}
			if !slices.Equal(r.Errors, want) {
				t.Errorf("errors %q, want %q", r.Errors, want)
			}
		}
		// The image's bands are the last thing in the file.
		off, _, err := f.Main().BlockInfo(ctx, 2, 2, band)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := validate(good[:off]); err == nil && r.Valid() {
			t.Errorf("a file cut off in band %d is valid", band+1)
		}
	}
}

// GDAL can also write the first tile of each band, then the second of each, and so on.
// The ghost area says INTERLEAVE=BAND there too, and only the metadata says TILE. Without
// that item, each band has to come after the one before.
func TestFullValidationOfTileInterleave(t *testing.T) {
	ctx := context.Background()
	const bands = 3
	for _, declared := range []bool{true, false} {
		s := Spec{Width: 96, Height: 96, Bands: bands, DataType: "uint8", BlockSize: 32, Compress: None, Interleave: Band,
			Overviews: Overviews{Mode: OverviewsNone}}
		if declared {
			s.MetadataDomains = map[string]map[string]string{"IMAGE_STRUCTURE": {"INTERLEAVE": "TILE"}}
		}
		data := write(t, s, newRamp(t, 96, 96, bands, "uint8"))
		f, _ := open(t, data)
		across, down := f.Main().Blocks()
		first, size, err := f.Main().BlockInfo(ctx, 0, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Move the tiles, which are all of one size, with their leaders and trailers.
		offsets, _ := f.Main().Tag(geotiff.TagTileOffsets)
		moved := bytes.Clone(data)
		for i := range bands * across * down {
			tile, band := i%(across*down), i/(across*down)
			from, to := first+int64(i)*(size+8), first+int64(tile*bands+band)*(size+8)
			copy(moved[to-4:to+size+4], data[from-4:from+size+4])
			f.ByteOrder().PutUint32(moved[offsets.Offset+int64(4*i):], uint32(to))
		}
		check := func(want ...string) {
			t.Helper()
			st := zarr.NewMemoryStore()
			st.Set(ctx, "f.tif", moved)
			r, err := Validate(ctx, st, "f.tif", &ValidateOptions{Full: true})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.Errors, want) {
				t.Errorf("declared %v: errors %q, want %q", declared, r.Errors, want)
			}
		}
		if !declared {
			check("Band 2 of main resolution image: offset of block (0, 0) is smaller than previous block",
				"Band 3 of main resolution image: offset of block (0, 0) is smaller than previous block")
			continue
		}
		check()
		// The trailer of band 2's tile (1, 1).
		moved[first+int64(4*bands+1)*(size+8)+size] ^= 0xff
		check("Band 2 of main resolution image: for block (1, 1), trailer bytes are invalid")
		// Exchange the first tiles of bands 1 and 2, which are alike but for their pixels.
		moved[first+int64(4*bands+1)*(size+8)+size] ^= 0xff
		f.ByteOrder().PutUint32(moved[offsets.Offset:], uint32(first+size+8))
		f.ByteOrder().PutUint32(moved[offsets.Offset+int64(4*across*down):], uint32(first))
		check("Main resolution image: offset of block (0, 0) is smaller than previous block")
	}
}

func TestSpecFromImageRoundTrip(t *testing.T) {
	ctx := context.Background()
	scale := 0.5
	in := Spec{
		Width: 200, Height: 100, Bands: 2, DataType: "float32", BlockSize: 64,
		EPSG: 4326, Transform: [6]float64{-10, 0.5, 0, 20, 0, -0.5}, NoData: math.NaN(),
		Metadata:  map[string]string{"KEY": "value"},
		BandInfo:  []BandInfo{{Description: "a", Scale: &scale}, {Unit: "m"}},
		Overviews: Overviews{Resampling: Average},
	}
	src := newRamp(t, 200, 100, 2, "float32")
	f, _ := open(t, write(t, in, src))
	out, err := SpecFromImage(f.Main())
	if err != nil {
		t.Fatal(err)
	}
	if out.Width != 200 || out.Height != 100 || out.Bands != 2 || out.DataType != "float32" {
		t.Errorf("spec %+v", out)
	}
	if out.Transform != in.Transform || out.GeoKeys == nil {
		t.Errorf("georef %v %+v", out.Transform, out.GeoKeys)
	}
	if nd, ok := out.NoData.(float64); !ok || nd == nd {
		t.Errorf("nodata %v", out.NoData)
	}
	if out.Metadata["KEY"] != "value" {
		t.Errorf("metadata %v", out.Metadata)
	}
	if out.BandInfo[0].Description != "a" || *out.BandInfo[0].Scale != 0.5 || out.BandInfo[1].Unit != "m" {
		t.Errorf("band info %+v", out.BandInfo)
	}
	// And the image is a Source: writing it again gives the same pixels.
	out.BlockSize = 64
	out.Overviews.Resampling = Average
	again := write(t, out, NewImageSource(f.Main()))
	g, _ := open(t, again)
	a, _ := f.Main().Read(ctx, geotiff.Window{}, nil)
	b, _ := g.Main().Read(ctx, geotiff.Window{}, nil)
	if !bytes.Equal(a.Data, b.Data) {
		t.Error("pixels differ")
	}
}

// SpecFromImage takes every GDAL_NODATA text that Image.NoData takes. It gives a number
// that the data type can hold, and the exact one for 64-bit integers.
func TestSpecFromImageNoData(t *testing.T) {
	const placeholder = "-1234567890123456789"
	for _, c := range []struct {
		dt, text string
		want     any
	}{
		{"float32", "-9999.8999999999996", -9999.900390625},
		{"float64", "-9999.8999999999996", -9999.9},
		{"float32", "1.#QNAN", math.NaN()}, // NaN from an old Windows runtime
		{"float32", "", nil},
		{"int64", "-9007199254740993", int64(-9007199254740993)},
		{"uint64", "18446744073709551615", uint64(math.MaxUint64)},
	} {
		data := write(t, Spec{Width: 16, Height: 16, Bands: 1, DataType: c.dt, BlockSize: 16, NoData: int64(-1234567890123456789)}, newRamp(t, 16, 16, 1, c.dt))
		if bytes.Count(data, []byte(placeholder)) != 1 {
			t.Fatal("no tag to change")
		}
		text := append([]byte(c.text), make([]byte, len(placeholder)-len(c.text))...)
		f, _ := open(t, bytes.Replace(data, []byte(placeholder), text, 1))
		s, err := SpecFromImage(f.Main())
		if err != nil {
			t.Errorf("GDAL_NODATA %q of a %s image: %v", c.text, c.dt, err)
		} else if fmt.Sprintf("%T %v", s.NoData, s.NoData) != fmt.Sprintf("%T %v", c.want, c.want) {
			t.Errorf("GDAL_NODATA %q of a %s image: %T %v, want %T %v", c.text, c.dt, s.NoData, s.NoData, c.want, c.want)
		}
	}
}

// A palette image is refused, and not copied as indices without their colours.
func TestSpecFromImagePalette(t *testing.T) {
	s := Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16}
	data := write(t, s, newRamp(t, 16, 16, 1, "uint8"))
	// The Photometric entry: tag 262, a SHORT, one value, MinIsBlack.
	i := bytes.Index(data, []byte{0x06, 0x01, 3, 0, 1, 0, 0, 0, geotiff.PhotometricMinIsBlack, 0})
	if i < 0 {
		t.Fatal("no Photometric entry")
	}
	data[i+8] = geotiff.PhotometricPalette
	f, _ := open(t, data)
	if _, err := SpecFromImage(f.Main()); !errors.Is(err, geotiff.ErrUnsupported) {
		t.Errorf("a palette image: %v", err)
	}
}

func TestCompressionOf(t *testing.T) {
	for tag, want := range map[int]Compression{1: None, 5: LZW, 8: Deflate, 32946: Deflate, 32773: PackBits, 50000: ZSTD, 34925: LZMA} {
		if got, ok := CompressionOf(tag); !ok || got != want {
			t.Errorf("%d: %q %v", tag, got, ok)
		}
	}
	if _, ok := CompressionOf(7); ok {
		t.Error("JPEG can be written?")
	}
}
