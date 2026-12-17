package consistency

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/geokeys"
	zarr "github.com/solomonsealed/zarr-go"
)

const corpusZip = "testdata/corpus.zip"

// manifestEntry is how gencorpus.py made a file.
type manifestEntry struct {
	Kind       string    `json:"kind"`
	DataType   string    `json:"dtype"`
	Bands      int       `json:"bands"`
	Compress   string    `json:"compress"`
	Predictor  int       `json:"predictor"`
	Interleave string    `json:"interleave"`
	BigTIFF    bool      `json:"bigtiff"`
	BlockSize  int       `json:"blocksize"`
	Resampling string    `json:"resampling"`
	Built      bool      `json:"built"`
	NoData     *string   `json:"nodata"`
	EPSG       int       `json:"epsg"`
	NoCRS      bool      `json:"no_crs"`
	Transform  []float64 `json:"transform"`
	Mask       bool      `json:"mask"`
	Note       string    `json:"note"`
	Expect     string    `json:"expect"`
	Level      int       `json:"level"`

	GeoTIFFVersion string `json:"geotiff_version"`
	Overviews      string `json:"overviews"`
	OverviewCount  int    `json:"overview_count"`
}

var (
	corpusOnce sync.Once
	corpusDir  string
	corpusErr  error
	manifest   map[string]manifestEntry
	corpusSums map[string]string
)

// corpus extracts the corpus into a temporary directory, once per test run.
func corpus(t testing.TB) (string, map[string]manifestEntry) {
	t.Helper()
	corpusOnce.Do(func() {
		r, err := zip.OpenReader(corpusZip)
		if err != nil {
			corpusErr = err
			return
		}
		defer r.Close()
		corpusDir, err = os.MkdirTemp("", "geotiff-corpus-")
		if err != nil {
			corpusErr = err
			return
		}
		corpusSums = map[string]string{}
		for _, f := range r.File {
			rc, err := f.Open()
			if err != nil {
				corpusErr = err
				return
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				corpusErr = err
				return
			}
			if f.Name == "manifest.json" {
				var m struct {
					Files map[string]manifestEntry `json:"files"`
				}
				if err := json.Unmarshal(data, &m); err != nil {
					corpusErr = err
					return
				}
				manifest = m.Files
				continue
			}
			if err := os.WriteFile(filepath.Join(corpusDir, f.Name), data, 0o644); err != nil {
				corpusErr = err
				return
			}
			h := sha256.Sum256(data)
			corpusSums[f.Name] = hex.EncodeToString(h[:])
		}
	})
	if corpusErr != nil {
		t.Fatalf("extracting the corpus: %v", corpusErr)
	}
	return corpusDir, manifest
}

// cleanTemp removes what the tests extracted and wrote.
func cleanTemp() {
	if corpusDir != "" {
		os.RemoveAll(corpusDir)
	}
	if goDir != "" {
		os.RemoveAll(goDir)
	}
}

func corpusNames(t testing.TB) []string {
	_, m := corpus(t)
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// fileRequest builds a request naming a corpus file.
func fileRequest(name string, extra map[string]any) map[string]any {
	req := map[string]any{"file": name, "sha256": corpusSums[name], "root": corpusDir}
	for k, v := range extra {
		req[k] = v
	}
	return req
}

type overviewDesc struct {
	Width         int      `json:"width"`
	Height        int      `json:"height"`
	Transform     []string `json:"transform"`
	SHA256        string   `json:"sha256"`
	ReadError     string   `json:"read_error"`
	MaskSHA256    string   `json:"mask_sha256"`
	MaskReadError string   `json:"mask_read_error"`
}

type ifdDesc struct {
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	Count      int     `json:"count"`
	DType      string  `json:"dtype"`
	IFDOffset  int64   `json:"ifd_offset"`
	Blocks     [][]int `json:"blocks"`
	BandBlocks []struct {
		Offsets []int64 `json:"offsets"`
		Sizes   []int64 `json:"sizes"`
	} `json:"band_blocks"`
	SHA256     string `json:"sha256"`
	MaskSHA256 string `json:"mask_sha256"`
	ReadError  string `json:"read_error"`
}

type describeResult struct {
	OpenError       *string             `json:"open_error"`
	Width           int                 `json:"width"`
	Height          int                 `json:"height"`
	Count           int                 `json:"count"`
	DTypes          []string            `json:"dtypes"`
	Blocks          [][]int             `json:"blocks"`
	Transform       []string            `json:"transform"`
	NoData          []*string           `json:"nodata"`
	Tags            map[string]string   `json:"tags"`
	BandTags        []map[string]string `json:"band_tags"`
	Scales          []string            `json:"scales"`
	Offsets         []string            `json:"offsets"`
	Units           []string            `json:"units"`
	Descriptions    []string            `json:"descriptions"`
	Structure       map[string]string   `json:"structure"`
	MaskFlags       [][]string          `json:"mask_flags"`
	EPSG            *int                `json:"epsg"`
	Authority       []string            `json:"authority"`
	OverviewFactors []int               `json:"overview_factors"`
	Overviews       []overviewDesc      `json:"overviews"`
	SHA256          string              `json:"sha256"`
	ReadError       string              `json:"read_error"`
	MaskSHA256      string              `json:"mask_sha256"`
	MaskReadError   string              `json:"mask_read_error"`
	IFDs            []ifdDesc           `json:"ifds"`
}

func parseHex(s string) float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		panic(err)
	}
	return v
}

func sameFloat(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	return a == b
}

func digest(nd *zarr.NDArray) string {
	h := sha256.Sum256(nd.Data)
	return hex.EncodeToString(h[:])
}

// TestCorpus compares every corpus file with GDAL: what opens, its structure, and
// every pixel of every IFD.
func TestCorpus(t *testing.T) {
	dir, m := corpus(t)
	o := getOracle(t)
	st := zarr.NewLocalStore(dir)
	for _, name := range corpusNames(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			checkFile(t, o, st, name, m[name])
		})
	}
}

func checkFile(t *testing.T, o *oracle, st zarr.Store, name string, entry manifestEntry) {
	ctx := context.Background()
	var d describeResult
	if err := o.call("describe", fileRequest(name, nil), &d); err != nil {
		t.Fatal(err)
	}
	f, err := geotiff.Open(ctx, st, name, nil)
	if d.OpenError != nil {
		if err == nil {
			t.Fatalf("GDAL refused the file (%s) and Go opened it", *d.OpenError)
		}
		summary.add(func(s *summaryCounts) { s.files++; s.refused++ })
		return
	}
	if err != nil {
		t.Fatalf("GDAL opened the file and Go refused it: %v", err)
	}
	summary.add(func(s *summaryCounts) { s.files++ })

	img := f.Main()
	if img.Width() != d.Width || img.Height() != d.Height || img.Bands() != d.Count {
		t.Errorf("size %dx%dx%d, GDAL has %dx%dx%d", img.Width(), img.Height(), img.Bands(), d.Width, d.Height, d.Count)
	}
	tw, th := img.TileSize()
	if want := d.Blocks[0]; th != want[0] || tw != want[1] {
		t.Errorf("block size %dx%d, GDAL has %dx%d", tw, th, want[1], want[0])
	}
	compareIFDs(t, f, d.IFDs)
	compareGeoreferencing(t, img, &d)
	compareMetadata(t, img, &d)
	compareMainPixels(t, img, &d, entry)
	compareOverviews(t, img, &d)
	compareWindows(t, o, name, f, d.IFDs)
}

func compareIFDs(t *testing.T, f *geotiff.File, ifds []ifdDesc) {
	ctx := context.Background()
	images := f.AllImages()
	if len(images) != len(ifds) {
		t.Fatalf("%d IFDs, GDAL has %d (%v)", len(images), len(ifds), f.Warnings())
	}
	for i, want := range ifds {
		img := images[i]
		if img.IFDOffset() != want.IFDOffset {
			t.Errorf("IFD %d at %d, GDAL has %d", i, img.IFDOffset(), want.IFDOffset)
		}
		if img.Width() != want.Width || img.Height() != want.Height || img.Bands() != want.Count {
			t.Errorf("IFD %d: %dx%dx%d, GDAL has %dx%dx%d", i, img.Width(), img.Height(), img.Bands(), want.Width, want.Height, want.Count)
		}
		across, down := img.Blocks()
		var checked int64
		for band, bb := range want.BandBlocks {
			if len(bb.Offsets) != across*down {
				t.Errorf("IFD %d: %d blocks per band, GDAL has %d", i, across*down, len(bb.Offsets))
				continue
			}
			b := band
			if img.PlanarConfig() != geotiff.PlanarPlanar {
				b = 0
			}
			for y := range down {
				for x := range across {
					off, size, err := img.BlockInfo(ctx, x, y, b)
					if err != nil {
						// GDAL reports a sparse or broken file's blocks as 0.
						t.Errorf("IFD %d block (%d, %d): %v", i, x, y, err)
						continue
					}
					k := y*across + x
					if off != bb.Offsets[k] || size != bb.Sizes[k] {
						t.Errorf("IFD %d band %d block (%d, %d): at %d size %d, GDAL has at %d size %d", i, band, x, y, off, size, bb.Offsets[k], bb.Sizes[k])
					}
					checked++
				}
			}
		}
		summary.add(func(s *summaryCounts) { s.ifds++; s.blocks += checked })

		nd, err := img.Read(ctx, geotiff.Window{}, nil)
		switch {
		case err != nil && errors.Is(err, geotiff.ErrUnsupported):
			if want.ReadError != "" {
				summary.add(func(s *summaryCounts) { s.readsRefused++ })
			} else {
				summary.add(func(s *summaryCounts) { s.unsupported++ })
			}
		case err != nil && want.ReadError != "":
			summary.add(func(s *summaryCounts) { s.readsRefused++ })
		case err != nil:
			t.Errorf("IFD %d: GDAL read it and Go did not: %v", i, err)
		case want.ReadError != "":
			t.Errorf("IFD %d: GDAL failed to read it (%s) and Go read it", i, want.ReadError)
		default:
			wantSum := want.SHA256
			if img.IsMask() && img.BitsPerSample() == 1 {
				wantSum = want.MaskSHA256
			}
			if got := digest(nd); got != wantSum {
				t.Errorf("IFD %d: pixels differ from GDAL's", i)
			} else {
				n := int64(len(nd.Data))
				summary.add(func(s *summaryCounts) { s.images++; s.pixels += n / int64(nd.DataType.Size) })
			}
		}
	}
}

func compareGeoreferencing(t *testing.T, img *geotiff.Image, d *describeResult) {
	gt, _ := img.Transform()
	for i, s := range d.Transform {
		if v := parseHex(s); !sameFloat(gt[i], v) {
			t.Errorf("transform %v, GDAL has %v at %d (%v)", gt, s, i, d.Transform)
			break
		}
	}
	code, ok := img.EPSG()
	_, vertical := img.GeoKeys().Short(geokeys.VerticalCRS)
	switch {
	case vertical:
		// GDAL builds a 3-D or compound CRS from the keys; EPSG gives its
		// horizontal part, as documented.
	case ok && (d.Authority == nil || d.Authority[1] != strconv.Itoa(code)):
		t.Errorf("EPSG %d, GDAL has %v", code, d.Authority)
	case !ok && d.Authority != nil && img.GeoKeys() != nil && !userDefined(img):
		t.Errorf("no EPSG code, GDAL has %v", d.Authority)
	}
	nodata, ok := img.NoData()
	for _, want := range d.NoData {
		// rasterio hides a nodata value that a double rounds out of the
		// type's range, as with uint64's maximum. The sparse files check the
		// exact value through their pixels.
		if want == nil && ok && img.DataType() == "uint64" {
			continue
		}
		switch {
		case want == nil && ok:
			t.Errorf("nodata %v, GDAL has none", nodata)
		case want != nil && !ok:
			t.Errorf("no nodata, GDAL has %v", *want)
		case want != nil && !sameFloat(nodata, parseHex(*want)):
			t.Errorf("nodata %v, GDAL has %v", nodata, *want)
		}
	}
}

// userDefined reports whether a file's CRS comes from user-defined keys, for
// which GDAL may recognise an authority that isn't in the file.
func userDefined(img *geotiff.Image) bool {
	dir := img.GeoKeys()
	for _, id := range []uint16{3072, 2048} {
		if v, ok := dir.Short(id); ok && v != 32767 && v != 0 {
			return false
		}
	}
	return true
}

func compareMetadata(t *testing.T, img *geotiff.Image, d *describeResult) {
	if got := img.Metadata(""); !sameStrings(got, d.Tags) {
		t.Errorf("metadata %v, GDAL has %v", got, d.Tags)
	}
	for band, want := range d.BandTags {
		if got := img.BandMetadata(band, ""); !sameStrings(got, want) {
			t.Errorf("band %d metadata %v, GDAL has %v", band, got, want)
		}
		if got := img.Unit(band); got != d.Units[band] {
			t.Errorf("band %d unit %q, GDAL has %q", band, got, d.Units[band])
		}
		if got := img.Description(band); got != d.Descriptions[band] {
			t.Errorf("band %d description %q, GDAL has %q", band, got, d.Descriptions[band])
		}
		scale, ok := img.Scale(band)
		if !ok {
			scale = 1
		}
		if want := parseHex(d.Scales[band]); !sameFloat(scale, want) {
			t.Errorf("band %d scale %v, GDAL has %v", band, scale, want)
		}
		offset, _ := img.Offset(band)
		if want := parseHex(d.Offsets[band]); !sameFloat(offset, want) {
			t.Errorf("band %d offset %v, GDAL has %v", band, offset, want)
		}
	}
}

func sameStrings(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func compareMainPixels(t *testing.T, img *geotiff.Image, d *describeResult, entry manifestEntry) {
	ctx := context.Background()
	if d.MaskSHA256 == "" && d.MaskReadError == "" {
		if img.Mask() != nil {
			t.Errorf("a mask GDAL doesn't report")
		}
		return
	}
	if img.Mask() == nil {
		t.Fatalf("no mask, GDAL has one")
	}
	nd, err := img.Mask().Read(ctx, geotiff.Window{}, nil)
	if d.MaskReadError != "" {
		if err == nil {
			t.Errorf("GDAL failed to read the mask (%s) and Go read it", d.MaskReadError)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if digest(nd) != d.MaskSHA256 {
		t.Errorf("mask differs from GDAL's")
	} else {
		summary.add(func(s *summaryCounts) { s.masks++ })
	}
}

func compareOverviews(t *testing.T, img *geotiff.Image, d *describeResult) {
	ctx := context.Background()
	ovs := img.Overviews()
	if len(ovs) != len(d.Overviews) {
		t.Fatalf("%d overviews, GDAL has %d", len(ovs), len(d.Overviews))
	}
	for i, want := range d.Overviews {
		ov := ovs[i]
		if ov.Width() != want.Width || ov.Height() != want.Height {
			t.Errorf("overview %d: %dx%d, GDAL has %dx%d", i, ov.Width(), ov.Height(), want.Width, want.Height)
		}
		gt, _ := ov.Transform()
		for k, s := range want.Transform {
			if !sameFloat(gt[k], parseHex(s)) {
				t.Errorf("overview %d: transform %v, GDAL has %v", i, gt, want.Transform)
				break
			}
		}
		nd, err := ov.Read(ctx, geotiff.Window{}, nil)
		switch {
		case err != nil && want.ReadError != "":
			// Both refused.
		case err != nil && errors.Is(err, geotiff.ErrUnsupported):
			continue
		case err != nil:
			t.Errorf("overview %d: %v", i, err)
			continue
		case want.ReadError != "":
			t.Errorf("overview %d: GDAL failed to read it (%s) and Go read it", i, want.ReadError)
		case digest(nd) != want.SHA256:
			t.Errorf("overview %d: pixels differ from GDAL's", i)
		}
		if want.MaskSHA256 != "" || want.MaskReadError != "" {
			if ov.Mask() == nil {
				t.Errorf("overview %d: no mask, GDAL has one", i)
				continue
			}
			md, err := ov.Mask().Read(ctx, geotiff.Window{}, nil)
			if want.MaskReadError != "" {
				if err == nil {
					t.Errorf("overview %d: GDAL failed to read the mask (%s) and Go read it", i, want.MaskReadError)
				}
				continue
			}
			if err != nil {
				t.Errorf("overview %d mask: %v", i, err)
			} else if digest(md) != want.MaskSHA256 {
				t.Errorf("overview %d: mask differs from GDAL's", i)
			} else {
				summary.add(func(s *summaryCounts) { s.masks++ })
			}
		}
	}
}

// compareWindows reads a few random windows of each image, with and without a
// band selection, from both sides.
func compareWindows(t *testing.T, o *oracle, name string, f *geotiff.File, ifds []ifdDesc) {
	ctx := context.Background()
	h := fnv.New64a()
	h.Write([]byte(name))
	rng := rand.New(rand.NewPCG(h.Sum64(), 7))
	for i, img := range f.AllImages() {
		if i >= len(ifds) || ifds[i].ReadError != "" {
			continue
		}
		for w := range 3 {
			win := geotiff.Window{Col: rng.IntN(img.Width()), Row: rng.IntN(img.Height())}
			win.Width = 1 + rng.IntN(img.Width()-win.Col)
			win.Height = 1 + rng.IntN(img.Height()-win.Row)
			var opts *geotiff.ReadOptions
			req := map[string]any{"ifd": i, "window": map[string]int{"col": win.Col, "row": win.Row, "width": win.Width, "height": win.Height}}
			if w == 2 && img.Bands() > 1 {
				// Bands out of order, and one twice.
				bands := []int{img.Bands() - 1, 0, img.Bands() - 1}
				opts = &geotiff.ReadOptions{Bands: bands}
				req["bands"] = bands
			}
			nd, err := img.Read(ctx, win, opts)
			if errors.Is(err, geotiff.ErrUnsupported) {
				return
			}
			if err != nil {
				t.Errorf("IFD %d window %+v: %v", i, win, err)
				continue
			}
			var want struct {
				Shape      []uint64 `json:"shape"`
				SHA256     string   `json:"sha256"`
				MaskSHA256 string   `json:"mask_sha256"`
			}
			if err := o.call("window", fileRequest(name, req), &want); err != nil {
				t.Errorf("IFD %d window %+v: GDAL: %v", i, win, err)
				continue
			}
			if !slices.Equal(nd.Shape, want.Shape) {
				t.Errorf("IFD %d window %+v: shape %v, GDAL has %v", i, win, nd.Shape, want.Shape)
			}
			wantSum := want.SHA256
			if img.IsMask() && img.BitsPerSample() == 1 {
				wantSum = want.MaskSHA256
			}
			if digest(nd) != wantSum {
				t.Errorf("IFD %d window %+v: pixels differ from GDAL's", i, win)
			} else {
				n := int64(len(nd.Data))
				summary.add(func(s *summaryCounts) { s.windows++; s.pixels += n / int64(nd.DataType.Size) })
			}
		}
	}
}

// TestNoCorpusFileIsMissing guards the corpus itself.
func TestCorpusCoverage(t *testing.T) {
	_, m := corpus(t)
	kinds := map[string]int{}
	for _, e := range m {
		kinds[e.Kind]++
	}
	for _, k := range []string{"cog", "gtiff", "sparse", "mask", "georef", "metadata", "rio_cogeo", "exporter", "edge", "unsupported", "validate"} {
		if kinds[k] == 0 {
			t.Errorf("no %s files in the corpus", k)
		}
	}
	if len(m) != len(corpusSums) {
		t.Errorf("%d files in the manifest, %d in the zip", len(m), len(corpusSums))
	}
	var names []string
	for k, n := range kinds {
		names = append(names, fmt.Sprintf("%s:%d", k, n))
	}
	slices.Sort(names)
	t.Log(strings.Join(names, " "))
}
