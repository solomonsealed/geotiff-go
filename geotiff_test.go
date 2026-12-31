package geotiff_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	"github.com/solomonsealed/geotiff-go/geokeys"
	zarr "github.com/solomonsealed/zarr-go"
	"github.com/solomonsealed/zarr-go/httpstore"
)

// countingStore records every ranged request.
type countingStore struct {
	zarr.Store
	mu       sync.Mutex
	requests []zarr.ByteRange
}

func (s *countingStore) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	s.mu.Lock()
	s.requests = append(s.requests, r)
	s.mu.Unlock()
	return s.Store.Get(ctx, key, r)
}

func (s *countingStore) reset() {
	s.mu.Lock()
	s.requests = nil
	s.mu.Unlock()
}

func (s *countingStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

// memSource is a cog.Source over arrays in memory.
type memSource struct {
	bands, width, height int
	dt                   zarr.DataType
	data                 []byte
}

func newMemSource(t testing.TB, width, height, bands int, dtName string) *memSource {
	t.Helper()
	dt, err := zarr.ParseDataType(dtName)
	if err != nil {
		t.Fatal(err)
	}
	m := &memSource{bands: bands, width: width, height: height, dt: dt, data: make([]byte, width*height*bands*dt.Size)}
	for i := range m.data {
		// Different in each byte position and compressible.
		m.data[i] = byte(i/dt.Size/7 + i%dt.Size*31)
	}
	return m
}

func (m *memSource) Levels() []cog.Size { return nil }

func (m *memSource) Read(_ context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	if level != 0 {
		return nil, fmt.Errorf("no level %d", level)
	}
	size := m.dt.Size
	out := make([]byte, 0, w.Width*w.Height*m.bands*size)
	for b := range m.bands {
		for y := w.Row; y < w.Row+w.Height; y++ {
			off := (b*m.height*m.width + y*m.width + w.Col) * size
			out = append(out, m.data[off:off+w.Width*size]...)
		}
	}
	return &zarr.NDArray{Shape: []uint64{uint64(m.bands), uint64(w.Height), uint64(w.Width)}, DataType: m.dt, Data: out}, nil
}

// writeCOG writes a COG and returns its bytes.
func writeCOG(t testing.TB, spec cog.Spec, src cog.Source) []byte {
	t.Helper()
	var out cog.Buffer
	if err := cog.Write(context.Background(), &out, spec, src); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func testCOG(t testing.TB) ([]byte, *memSource) {
	t.Helper()
	src := newMemSource(t, 1000, 700, 1, "uint16")
	data := writeCOG(t, cog.Spec{
		Width: 1000, Height: 700, Bands: 1, DataType: "uint16", BlockSize: 256,
		Overviews: cog.Overviews{Resampling: cog.Nearest},
		EPSG:      32610, Transform: [6]float64{500000, 10, 0, 4000000, 0, -10},
		NoData: 7, Metadata: map[string]string{"SOURCE": "test"},
	}, src)
	return data, src
}

func memStore(t testing.TB, key string, data []byte) *zarr.MemoryStore {
	t.Helper()
	st := zarr.NewMemoryStore()
	if err := st.Set(context.Background(), key, data); err != nil {
		t.Fatal(err)
	}
	return st
}

// The plan's central promise: one ranged request gets the header and every IFD, and
// a window read fetches only the tiles it touches, in one merged request.
func TestRangeRequests(t *testing.T) {
	ctx := context.Background()
	data, src := testCOG(t)
	st := &countingStore{Store: memStore(t, "a.tif", data)}
	f, err := geotiff.Open(ctx, st, "a.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.count() != 1 {
		t.Errorf("Open made %d requests: %v", st.count(), st.requests)
	}
	img := f.Main()
	if got := len(img.Overviews()); got != 2 {
		t.Fatalf("%d overviews", got)
	}

	st.reset()
	// Two tiles of the second row: the first read also needs the block arrays,
	// which the prefix already holds in a small file like this one.
	win := geotiff.Window{Col: 200, Row: 300, Width: 100, Height: 50}
	nd, err := img.Read(ctx, win, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.count() > 1 {
		t.Errorf("a read of two adjacent tiles made %d requests: %v", st.count(), st.requests)
	}
	want, _ := src.Read(ctx, 0, win)
	if !bytes.Equal(nd.Data, want.Data) {
		t.Error("wrong pixels")
	}

	// Far apart tiles with a small gap allowance are separate requests.
	st.reset()
	if _, err := img.Read(ctx, geotiff.Window{}, &geotiff.ReadOptions{MaxGap: 1, MaxSpan: 1}); err != nil {
		t.Fatal(err)
	}
	across, down := img.Blocks()
	if st.count() != across*down {
		t.Errorf("%d requests for %d tiles with merging off", st.count(), across*down)
	}
	st.reset()
	if _, err := img.Read(ctx, geotiff.Window{}, nil); err != nil {
		t.Fatal(err)
	}
	if st.count() != 1 {
		t.Errorf("%d requests for a whole image of contiguous tiles", st.count())
	}
}

// sizeless is a store that refuses a range past the end without giving the size.
type sizeless struct{ zarr.Store }

func (s sizeless) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	data, ok, err := s.Store.Get(ctx, key, r)
	if errors.Is(err, zarr.ErrOutOfRange) {
		err = &zarr.RangeError{Range: r, Size: -1}
	}
	return data, ok, err
}

// A file smaller than the prefix must open on stores that refuse a range past the
// end, as LocalStore and MemoryStore do, also when they don't know the size.
func TestSmallFile(t *testing.T) {
	ctx := context.Background()
	src := newMemSource(t, 16, 16, 1, "uint8")
	data := writeCOG(t, cog.Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16, Compress: cog.None}, src)
	for _, st := range []zarr.Store{memStore(t, "a.tif", data), sizeless{memStore(t, "a.tif", data)}} {
		f, err := geotiff.Open(ctx, st, "a.tif", nil)
		if err != nil {
			t.Fatal(err)
		}
		nd, err := f.Main().Read(ctx, geotiff.Window{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(nd.Data, src.data) {
			t.Error("wrong pixels")
		}
	}
}

func TestHTTPStore(t *testing.T) {
	ctx := context.Background()
	data, src := testCOG(t)
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/a.tif") {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "a.tif", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	st, err := httpstore.New(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := geotiff.Open(ctx, st, "a.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0] != "bytes=0-16383" {
		t.Errorf("Open sent %v", ranges)
	}
	win := geotiff.Window{Col: 300, Row: 100, Width: 50, Height: 60}
	nd, err := f.Main().Read(ctx, win, nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := src.Read(ctx, 0, win)
	if !bytes.Equal(nd.Data, want.Data) {
		t.Error("wrong pixels")
	}
	if code, ok := f.Main().EPSG(); !ok || code != 32610 {
		t.Errorf("EPSG %d %v", code, ok)
	}

	if _, err := geotiff.Open(ctx, st, "missing", nil); err == nil {
		t.Error("no error for a missing object")
	}
}

// countingWriter counts the bytes of a response body.
type countingWriter struct {
	http.ResponseWriter
	n *int
}

func (w countingWriter) Write(b []byte) (int, error) {
	*w.n += len(b)
	return w.ResponseWriter.Write(b)
}

// Open reads again after a range that ran past the end of the file, once and to
// the end, and after any other error not at all.
func TestOpenRequests(t *testing.T) {
	ctx := context.Background()
	src := newMemSource(t, 16, 16, 1, "uint8")
	data := writeCOG(t, cog.Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16, Compress: cog.None}, src)
	size := len(data)
	if size >= 16<<10 {
		t.Fatalf("a %d-byte file fits the prefix", size)
	}
	serve := func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.tif", time.Time{}, bytes.NewReader(data))
	}
	for _, tc := range []struct {
		name     string
		handler  http.HandlerFunc
		status   int // of the error, or 0 for none
		requests int
		bytes    int
	}{
		// ServeContent shortens a range past the end to the bytes there are.
		{"short 206", serve, 0, 2, 2 * size},
		{"416", func(w http.ResponseWriter, r *http.Request) {
			var first, last int
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err == nil && last >= size {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			serve(w, r)
		}, 0, 2, size},
		// The object fits within the prefix, so both responses end at EOF.
		{"ignored Range", func(w http.ResponseWriter, r *http.Request) {
			w.Write(data)
		}, 0, 2, 2 * size},
		{"403", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}, http.StatusForbidden, 1, 0},
		{"206 for other bytes", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 100-199/%d", size))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[100:200])
		}, -1, 1, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var ranges []string
			sent := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				ranges = append(ranges, r.Header.Get("Range"))
				tc.handler(countingWriter{w, &sent}, r)
			}))
			defer srv.Close()
			st, err := httpstore.New(srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			f, err := geotiff.Open(ctx, st, "a.tif", nil)
			var he *httpstore.HTTPError
			switch {
			case tc.status == 0 && err != nil:
				t.Fatal(err)
			case tc.status == 0 && f.Main().Width() != 16:
				t.Errorf("width %d", f.Main().Width())
			case tc.status != 0 && err == nil:
				t.Error("no error")
			case tc.status > 0 && (!errors.As(err, &he) || he.Status != tc.status):
				t.Errorf("error %v, want the status %d", err, tc.status)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(ranges) != tc.requests || sent != tc.bytes {
				t.Errorf("%d requests %q and %d bytes, want %d requests and %d bytes", len(ranges), ranges, sent, tc.requests, tc.bytes)
			}
		})
	}
}

type ignoredRangeTransport struct {
	data     []byte
	requests []string
	read     int
}

func (t *ignoredRangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.requests = append(t.requests, req.Header.Get("Range"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(&countedBody{Reader: bytes.NewReader(t.data), n: &t.read}),
	}, nil
}

type countedBody struct {
	io.Reader
	n *int
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	*b.n += n
	return n, err
}

func TestOpenStopsAtPrefixWhenHTTPRangeIsIgnored(t *testing.T) {
	src := newMemSource(t, 256, 256, 1, "uint8")
	data := writeCOG(t, cog.Spec{Width: 256, Height: 256, Bands: 1, BlockSize: 32,
		DataType: "uint8", Compress: cog.None, Overviews: cog.Overviews{Mode: cog.OverviewsNone}}, src)
	const prefix = 16 << 10
	if len(data) <= prefix {
		t.Fatalf("%d-byte fixture must be larger than the %d-byte prefix", len(data), prefix)
	}
	tr := &ignoredRangeTransport{data: data}
	st, err := httpstore.New("https://example.invalid", &http.Client{Transport: tr})
	if err != nil {
		t.Fatal(err)
	}
	f, err := geotiff.Open(t.Context(), st, "a.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.Main().Width() != 256 {
		t.Errorf("width = %d, want 256", f.Main().Width())
	}
	if !slices.Equal(tr.requests, []string{"bytes=0-16383"}) || tr.read != prefix {
		t.Errorf("Open sent %v and read %d bytes from a %d-byte object", tr.requests, tr.read, len(data))
	}
}

// An IFD near the end of the file, where GDAL's GTiff driver writes a mask's, takes
// two reads past the prefix: the first runs past the end and the second reads to it.
func TestOpenIFDNearTheEnd(t *testing.T) {
	ctx := context.Background()
	src := newMemSource(t, 16, 16, 1, "uint8")
	data := writeCOG(t, cog.Spec{Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16, Compress: cog.None}, src)
	// Append a copy of the first IFD after 20,000 bytes, as the next IFD.
	le := binary.LittleEndian
	first := int(le.Uint32(data[4:]))
	end := first + 2 + 12*int(le.Uint16(data[first:]))
	if le.Uint32(data[end:]) != 0 {
		t.Fatal("the file has a second IFD")
	}
	ifd := append([]byte(nil), data[first:end+4]...)
	data = append(data, make([]byte, 20000-len(data))...)
	le.PutUint32(data[end:], uint32(len(data)))
	data = append(data, ifd...)

	st := &countingStore{Store: memStore(t, "a.tif", data)}
	f, err := geotiff.Open(ctx, st, "a.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(f.AllImages()); n != 2 || len(f.Warnings()) != 0 {
		t.Errorf("%d images, warnings %q", n, f.Warnings())
	}
	want := []zarr.ByteRange{{Offset: 0, Length: 16 << 10}, {Offset: 20000, Length: 16 << 10}, {Offset: 20000, Length: int64(len(ifd))}}
	if !slices.Equal(st.requests, want) {
		t.Errorf("requests %v, want %v", st.requests, want)
	}
}

// maskedSource is a memSource with a mask: the left half of each row is invalid.
type maskedSource struct{ *memSource }

func (m maskedSource) ReadMask(_ context.Context, level int, w geotiff.Window) (*zarr.NDArray, error) {
	out := make([]byte, w.Width*w.Height)
	for y := range w.Height {
		for x := range w.Width {
			if w.Col+x >= m.width/2 {
				out[y*w.Width+x] = 255
			}
		}
	}
	return &zarr.NDArray{Shape: []uint64{uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("uint8"), Data: out}, nil
}

// A read that repeats a band fills every copy, of a 1-bit mask as of an image.
func TestMaskReadWithRepeatedBand(t *testing.T) {
	ctx := context.Background()
	data := writeCOG(t, cog.Spec{
		Width: 40, Height: 30, Bands: 2, DataType: "uint8", BlockSize: 16, Mask: true,
		Overviews: cog.Overviews{Mode: cog.OverviewsNone},
	}, maskedSource{newMemSource(t, 40, 30, 2, "uint8")})
	f, err := geotiff.Open(ctx, memStore(t, "f.tif", data), "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	img := f.Main()
	mask := img.Mask()
	if mask == nil || mask.BitsPerSample() != 1 {
		t.Fatalf("mask %v", mask)
	}
	// Across tiles, and across the mask's edge at column 20.
	win := geotiff.Window{Col: 3, Row: 5, Width: 30, Height: 20}
	plane := win.Width * win.Height
	maskPlane := make([]byte, plane)
	for i := range maskPlane {
		if win.Col+i%win.Width >= 20 {
			maskPlane[i] = 255
		}
	}
	for _, tc := range []struct {
		name  string
		img   *geotiff.Image
		bands []int
	}{
		{"image", img, []int{1, 0, 1}},
		{"mask", mask, []int{0, 0, 0}},
	} {
		all, err := tc.img.Read(ctx, win, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.img == mask && !bytes.Equal(all.Data, maskPlane) {
			t.Fatalf("mask: %d of %d pixels valid, want %d", bytes.Count(all.Data, []byte{255}), plane, bytes.Count(maskPlane, []byte{255}))
		}
		got, err := tc.img.Read(ctx, win, &geotiff.ReadOptions{Bands: tc.bands})
		if err != nil {
			t.Fatal(err)
		}
		if want := []uint64{3, uint64(win.Height), uint64(win.Width)}; !slices.Equal(got.Shape, want) {
			t.Fatalf("%s: shape %v, want %v", tc.name, got.Shape, want)
		}
		for slot, b := range tc.bands {
			dup, want := got.Data[slot*plane:(slot+1)*plane], all.Data[b*plane:(b+1)*plane]
			if !bytes.Equal(dup, want) {
				t.Errorf("%s: copy %d of band %d differs from a read of every band, with %d bytes of 255, not %d",
					tc.name, slot, b, bytes.Count(dup, []byte{255}), bytes.Count(want, []byte{255}))
			}
		}
	}
}

// Bands can be read in any order, and more than once, out of pixels of any sample size.
func TestReadPicksBands(t *testing.T) {
	ctx := context.Background()
	win := geotiff.Window{Col: 3, Row: 5, Width: 30, Height: 20} // parts of six tiles
	for _, dt := range []string{"uint8", "int16", "float32", "float64"} {
		for bands := 2; bands <= 5; bands++ {
			src := newMemSource(t, 40, 30, bands, dt)
			data := writeCOG(t, cog.Spec{
				Width: 40, Height: 30, Bands: bands, DataType: dt, BlockSize: 16,
				Overviews: cog.Overviews{Mode: cog.OverviewsNone},
			}, src)
			f, err := geotiff.Open(ctx, memStore(t, "f.tif", data), "f.tif", nil)
			if err != nil {
				t.Fatal(err)
			}
			all, _ := src.Read(ctx, 0, win)
			plane := len(all.Data) / bands
			for _, list := range [][]int{nil, {bands - 1}, {1, 0, 1}, {bands - 1, 0, 1, 0}} {
				got, err := f.Main().Read(ctx, win, &geotiff.ReadOptions{Bands: list})
				if err != nil {
					t.Fatal(err)
				}
				want := all.Data
				if list != nil {
					want = nil
					for _, b := range list {
						want = append(want, all.Data[b*plane:(b+1)*plane]...)
					}
				}
				if !bytes.Equal(got.Data, want) {
					t.Errorf("%s: bands %v of %d differ", dt, list, bands)
				}
			}
		}
	}
}

// dropAt is a store whose reads at one offset fail, as a dropped connection does.
type dropAt struct {
	zarr.Store
	offset int64
}

var errReset = errors.New("connection reset")

func (s dropAt) Get(ctx context.Context, key string, r zarr.ByteRange) ([]byte, bool, error) {
	if r.Offset == s.offset {
		return nil, false, errReset
	}
	return s.Store.Get(ctx, key, r)
}

// A later IFD that can't be read is an error from Open, and not a file without its
// mask or overviews. One past the end of the file ends the chain with a warning.
func TestOpenFailsWhenAnIFDCannotBeRead(t *testing.T) {
	ctx := context.Background()
	src := maskedSource{newMemSource(t, 256, 256, 1, "uint8")}
	data := writeCOG(t, cog.Spec{Width: 256, Height: 256, Bands: 1, DataType: "uint8", BlockSize: 128,
		Mask: true, Overviews: cog.Overviews{Resampling: cog.Nearest}}, src)
	st := memStore(t, "a.tif", data)
	// A short prefix leaves each IFD to requests of its own, as a mask's IFD is
	// in a file from GDAL's GTiff driver, which writes it after the tiles.
	opts := &geotiff.Options{PrefixSize: 64}
	f, err := geotiff.Open(ctx, st, "a.tif", opts)
	if err != nil {
		t.Fatal(err)
	}
	img := f.Main()
	if img.Mask() == nil || len(img.Overviews()) == 0 || len(f.Warnings()) != 0 {
		t.Fatalf("mask %t, %d overviews, warnings %q", img.Mask() != nil, len(img.Overviews()), f.Warnings())
	}
	mask := img.Mask()
	for name, off := range map[string]int64{
		"mask":               mask.IFDOffset(),
		"overview":           img.Overviews()[0].IFDOffset(),
		"mask's next offset": mask.IFDOffset() + 2 + 12*int64(len(mask.Tags())),
	} {
		got, err := geotiff.Open(ctx, dropAt{st, off}, "a.tif", opts)
		if !errors.Is(err, errReset) {
			t.Errorf("%s: error %v", name, err)
			if got != nil {
				t.Errorf("%s: opened with a mask: %t, %d overviews, and warnings %q", name, got.Main().Mask() != nil, len(got.Main().Overviews()), got.Warnings())
			}
		}
	}

	// The same IFD past the end of a cut file ends the chain.
	last := f.AllImages()[len(f.AllImages())-1].IFDOffset()
	for _, size := range []int64{last, last + 10} {
		got, err := geotiff.Open(ctx, memStore(t, "a.tif", data[:size]), "a.tif", opts)
		if err != nil {
			t.Errorf("cut at %d: %v", size, err)
			continue
		}
		if len(got.AllImages()) != len(f.AllImages())-1 || len(got.Warnings()) != 1 {
			t.Errorf("cut at %d: %d IFDs of %d, warnings %q", size, len(got.AllImages()), len(f.AllImages()), got.Warnings())
		}
	}
}

// An overview or mask that can't attach belongs to no image, with a warning, and
// the IFDs after it attach to the main image.
func TestUnattachedIFDIsNoBase(t *testing.T) {
	ctx := context.Background()
	// A COG's first overview made an overview's mask, with no overview to belong
	// to, before its second overview.
	data, _ := testCOG(t)
	le := binary.LittleEndian
	first := le.Uint32(data[4:])
	second := le.Uint32(data[first+2+12*uint32(le.Uint16(data[first:])):])
	patched := false
	for i := range uint32(le.Uint16(data[second:])) {
		if e := data[second+2+12*i:]; le.Uint16(e) == geotiff.TagNewSubfileType {
			le.PutUint32(e[8:], 5)
			patched = true
		}
	}
	if !patched {
		t.Fatal("no NewSubfileType in the second IFD")
	}
	f, err := geotiff.Open(ctx, memStore(t, "f.tif", data), "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	all := f.AllImages()
	if len(all) != 3 {
		t.Fatalf("%d IFDs, want 3", len(all))
	}
	img, stray, ov := all[0], all[1], all[2]
	if ovs := img.Overviews(); len(ovs) != 1 || ovs[0] != ov || ov.Base() != img {
		t.Errorf("the main image has %d overviews, and IFD 2's base is IFD %d", len(ovs), ov.Base().Index())
	}
	if stray.Base() != stray || stray.IsMask() {
		t.Errorf("IFD 1: base IFD %d, mask %t", stray.Base().Index(), stray.IsMask())
	}
	want := []string{fmt.Sprintf("IFD at %d: an overview's mask, 500x350x1, belongs to no image", stray.IFDOffset())}
	if !slices.Equal(f.Warnings(), want) {
		t.Errorf("warnings %q, want %q", f.Warnings(), want)
	}
	if images := f.Images(); len(images) != 1 || images[0] != img {
		t.Errorf("%d images", len(images))
	}

	// Each case's IFDs are {NewSubfileType, width, height, bands}. An overview is
	// 1, a mask 4 and an overview's mask 5.
	main := [4]uint32{0, 8, 8, 1}
	overviews := func(n int) [][4]uint32 { return slices.Repeat([][4]uint32{{1, 4, 4, 1}}, n) }
	for _, tc := range []struct {
		name string
		ifds [][4]uint32
		// Each IFD's parent, or -1.
		parents []int
	}{
		{"overview's mask with no overview", [][4]uint32{main, {5, 4, 4, 1}, {1, 4, 4, 1}},
			[]int{-1, -1, 0}},
		{"second mask", [][4]uint32{main, {4, 8, 8, 1}, {4, 8, 8, 1}, {1, 4, 4, 1}, {5, 4, 4, 1}},
			[]int{-1, 0, -1, 0, 3}},
		{"mask of another size", [][4]uint32{main, {4, 4, 4, 1}, {4, 8, 8, 1}},
			[]int{-1, -1, 0}},
		{"overview with other bands", [][4]uint32{main, {1, 4, 4, 2}, {1, 4, 4, 1}},
			[]int{-1, -1, 0}},
		// GDAL keeps 30 overviews. The 31st's mask goes to the first overview.
		{"31st overview", slices.Concat([][4]uint32{main}, overviews(31), [][4]uint32{{5, 4, 4, 1}}),
			slices.Concat([]int{-1}, slices.Repeat([]int{0}, 30), []int{-1, 1})},
		{"first IFD an overview", [][4]uint32{{1, 8, 8, 1}, {1, 4, 4, 1}},
			[]int{-1, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := geotiff.Open(ctx, memStore(t, "f.tif", ifdChain(tc.ifds)), "f.tif", nil)
			if err != nil {
				t.Fatal(err)
			}
			all := f.AllImages()
			if len(all) != len(tc.ifds) {
				t.Fatalf("%d IFDs, want %d", len(all), len(tc.ifds))
			}
			var wantWarnings []string
			for i, img := range all {
				parent := -1
				for _, p := range all {
					if p.Mask() == img || slices.Contains(p.Overviews(), img) {
						parent = p.Index()
					}
				}
				if parent != tc.parents[i] {
					t.Errorf("IFD %d belongs to IFD %d, want %d", i, parent, tc.parents[i])
				}
				if i > 0 && tc.parents[i] == -1 {
					wantWarnings = append(wantWarnings, fmt.Sprintf("IFD at %d: ", img.IFDOffset()))
				}
			}
			warnings := f.Warnings()
			if len(warnings) != len(wantWarnings) {
				t.Fatalf("warnings %q, want one each for %q", warnings, wantWarnings)
			}
			for i, w := range warnings {
				if !strings.HasPrefix(w, wantWarnings[i]) || !strings.HasSuffix(w, "belongs to no image") {
					t.Errorf("warning %q, want one for %q", w, wantWarnings[i])
				}
			}
			if images := f.Images(); len(images) != 1 || images[0] != all[0] {
				t.Errorf("%d images", len(images))
			}
		})
	}
}

// ifdChain builds a classic TIFF, little-endian, with a chain of IFDs from offset
// 8. Each is an 8-bit strip of up to two bands, given as {NewSubfileType, width,
// height, bands}.
func ifdChain(ifds [][4]uint32) []byte {
	le := binary.LittleEndian
	const entries = 7
	size := 2 + 12*entries + 4
	strip := uint32(8 + len(ifds)*size)
	out := []byte("II\x2a\x00\x08\x00\x00\x00")
	for k, d := range ifds {
		subfile, width, height, bands := d[0], d[1], d[2], d[3]
		out = le.AppendUint16(out, entries)
		for _, e := range []struct {
			id, typ      uint16
			count, value uint32
		}{
			{geotiff.TagNewSubfileType, geotiff.TypeLong, 1, subfile},
			{geotiff.TagImageWidth, geotiff.TypeLong, 1, width},
			{geotiff.TagImageLength, geotiff.TypeLong, 1, height},
			{geotiff.TagBitsPerSample, geotiff.TypeShort, bands, 8 | 8<<16},
			{geotiff.TagStripOffsets, geotiff.TypeLong, 1, strip},
			{geotiff.TagSamplesPerPixel, geotiff.TypeShort, 1, bands},
			{geotiff.TagStripByteCounts, geotiff.TypeLong, 1, width * height * bands},
		} {
			out = le.AppendUint16(out, e.id)
			out = le.AppendUint16(out, e.typ)
			out = le.AppendUint32(out, e.count)
			out = le.AppendUint32(out, e.value)
		}
		next := uint32(0)
		if k < len(ifds)-1 {
			next = uint32(8 + (k+1)*size)
		}
		out = le.AppendUint32(out, next)
	}
	return append(out, make([]byte, 8*8*2)...)
}

// GDAL 3.12.2 attaches reduced images and masks to the first dataset even
// when a second page precedes them in the IFD chain.
func TestMultipageOverviewAndMask(t *testing.T) {
	ctx := context.Background()
	data := ifdChain([][4]uint32{{0, 8, 8, 1}, {2, 6, 6, 1}, {1, 4, 4, 1}, {4, 8, 8, 1}, {5, 4, 4, 1}})
	f, err := geotiff.Open(ctx, memStore(t, "pages.tif", data), "pages.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	all, pages := f.AllImages(), f.Images()
	if len(all) != 5 || len(pages) != 2 || pages[0] != all[0] || pages[1] != all[1] {
		t.Fatalf("got %d IFDs and %d standalone images", len(all), len(pages))
	}
	if got := f.Main().Overviews(); !slices.Equal(got, []*geotiff.Image{all[2]}) || f.Main().Mask() != all[3] || all[2].Mask() != all[4] {
		t.Errorf("main has %d overviews, mask %v, overview mask %v", len(got), f.Main().Mask() != nil, all[2].Mask() != nil)
	}
	if len(pages[1].Overviews()) != 0 || pages[1].Mask() != nil || len(f.Warnings()) != 0 {
		t.Errorf("second page has %d overviews, mask %v, warnings %q", len(pages[1].Overviews()), pages[1].Mask() != nil, f.Warnings())
	}
}

func TestOpenErrors(t *testing.T) {
	ctx := context.Background()
	st := zarr.NewMemoryStore()
	if _, err := geotiff.Open(ctx, st, "missing.tif", nil); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	for name, data := range map[string][]byte{
		"empty":  {},
		"short":  []byte("II"),
		"text":   []byte("this is not a TIFF file at all"),
		"magic":  []byte("II\x2a\x01\x08\x00\x00\x00"),
		"noifd":  []byte("II\x2a\x00\x00\x00\x00\x00"),
		"past":   []byte("II\x2a\x00\xff\xff\xff\x00"),
		"tags0":  []byte("II\x2a\x00\x08\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
		"big":    []byte("II\x2b\x00\x08\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"),
		"bigoff": []byte("II\x2b\x00\x04\x00\x00\x00\x10\x00\x00\x00\x00\x00\x00\x00"),
	} {
		st.Set(ctx, name, data)
		if _, err := geotiff.Open(ctx, st, name, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// AREA_OR_POINT is an item only of a file that has GTRasterTypeGeoKey, as in
// GDAL: GDAL 3.12.2 reports none for a directory without the key, Point for
// RasterPixelIsPoint and Area for every other value.
func TestAreaOrPointNeedsTheRasterTypeKey(t *testing.T) {
	ctx := context.Background()
	le := binary.LittleEndian
	for name, c := range map[string]struct {
		keys []uint16 // after GTModelType
		want string
	}{
		"no raster type":      {nil, ""},
		"pixel is area":       {[]uint16{geokeys.GTRasterType, 0, 1, geokeys.RasterPixelIsArea}, "Area"},
		"pixel is point":      {[]uint16{geokeys.GTRasterType, 0, 1, geokeys.RasterPixelIsPoint}, "Point"},
		"another raster type": {[]uint16{geokeys.GTRasterType, 0, 1, 3}, "Area"},
	} {
		dir := append([]uint16{1, 1, 0, uint16(1 + len(c.keys)/4), geokeys.GTModelType, 0, 1, geokeys.ModelGeographic}, c.keys...)
		const dirAt = 8 + 2 + 6*12 + 4
		var tail []byte
		for _, v := range dir {
			tail = le.AppendUint16(tail, v)
		}
		tail = append(tail, 0x7f) // the pixel
		file := classicIFD([][3]uint32{
			{256, 1, 1}, {257, 1, 1}, {258, 1, 8}, {273, 1, uint32(dirAt + 2*len(dir))}, {279, 1, 1},
			{34735, uint32(len(dir)), dirAt},
		}, map[int]uint16{5: 3}, tail)
		f, err := geotiff.Open(ctx, memStore(t, "a", file), "a", nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		img := f.Main()
		if img.GeoKeys() == nil {
			t.Fatalf("%s: no GeoKey directory", name)
		}
		if got, ok := img.Metadata("")["AREA_OR_POINT"]; got != c.want || ok != (c.want != "") {
			t.Errorf("%s: AREA_OR_POINT=%q, %v; want %q", name, got, ok, c.want)
		}
	}
}

// The nodata value of a float32 image has to equal its nodata pixels, and an empty tag
// is no value. The wanted values are those of GDAL 3.13.3.
func TestNoDataIsRoundedForFloat32(t *testing.T) {
	le := binary.LittleEndian
	for _, c := range []struct {
		text string
		want float64
		ok   bool
	}{
		{"-9999.8999999999996", -9999.900390625, true},
		{"0.10000000000000001", 0.10000000149011612, true},
		{"1e+20", 1.0000000200408773e+20, true},
		{"16777217", 16777216, true},
		{"-3.4028235e+38", -math.MaxFloat32, true}, // the shortest text for it
		{"-1.7976931348623157e+308", math.Inf(-1), true},
		{"1e-50", 0, true},
		{"nan", math.NaN(), true},
		{"inf", math.Inf(1), true},
		{"", 0, false},
	} {
		const tailAt = 8 + 2 + 7*12 + 4
		text := append([]byte(c.text), make([]byte, 5)...) // more than fits in the entry
		file := classicIFD([][3]uint32{
			{256, 1, 1}, {257, 1, 1}, {258, 1, 32}, {273, 1, tailAt}, {279, 1, 4}, {339, 1, 3},
			{42113, uint32(len(text)), tailAt + 4},
		}, map[int]uint16{6: 2}, append(le.AppendUint32(nil, 0), text...))
		f, err := geotiff.Open(context.Background(), memStore(t, "a", file), "a", nil)
		if err != nil {
			t.Fatalf("%q: %v", c.text, err)
		}
		img := f.Main()
		got, ok := img.NoData()
		if ok != c.ok || got != c.want && !(math.IsNaN(got) && math.IsNaN(c.want)) {
			t.Errorf("GDAL_NODATA %q of a %s image: %v, %v; want %v, %v", c.text, img.DataType(), got, ok, c.want, c.ok)
		}
	}
}

// GDAL keeps the scale and offset of one band with a vertical CRS in the Z values of
// ModelPixelScale and ModelTiepoint. The wanted values are those of GDAL 3.13.3,
// except for the scales of 0 and NaN.
func TestScaleWithVerticalCRS(t *testing.T) {
	const (
		model, geodetic, projected = geokeys.GTModelType, geokeys.GeodeticCRS, geokeys.ProjectedCRS
		vertical, datum, units     = geokeys.VerticalCRS, geokeys.VerticalDatum, geokeys.VerticalUnits
		items                      = `<Item name="OFFSET" sample="0" role="offset">9</Item><Item name="SCALE" sample="0" role="scale">0.3</Item>`
	)
	for name, c := range map[string]struct {
		minor         uint16   // 1 for GeoTIFF 1.1
		keys          []uint16 // each ID and its value
		z             []float64
		bands         int
		items         string
		scale, offset float64 // 1 and 0 for none
	}{
		"projected":             {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0.1, 0, 5}, 1, "", 0.1, 5},
		"geographic":            {1, []uint16{model, 2, geodetic, 4326, vertical, 32767}, []float64{0.01, 0, -100}, 1, "", 0.01, -100},
		"only a vertical datum": {1, []uint16{model, 1, projected, 32633, datum, 5171}, []float64{0.1, 0, 0}, 1, "", 0.1, 0},
		"only a vertical unit":  {1, []uint16{model, 1, projected, 32633, units, 9001}, []float64{1, 0, 5}, 1, "", 1, 5},
		"a tiepoint above 0":    {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0.5, 2, 5}, 1, "", 0.5, 4},
		"items as well":         {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0.1, 0, 5}, 1, items, 0.1, 5},
		"items alone":           {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0, 0, 0}, 1, items, 0.3, 9},
		"no Z of the pixels":    {1, []uint16{model, 1, projected, 32633, vertical, 5773}, nil, 1, items, 0.3, 9},
		"two bands":             {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0.1, 0, 5}, 2, items, 0.3, 9},
		"no vertical CRS":       {1, []uint16{model, 1, projected, 32633}, []float64{0.1, 0, 5}, 1, "", 1, 0},
		"a private code":        {1, []uint16{model, 1, projected, 32633, vertical, 40000}, []float64{0.1, 0, 5}, 1, "", 1, 0},
		"geocentric":            {1, []uint16{model, 3, geodetic, 4978, vertical, 5773}, []float64{0.1, 0, 5}, 1, "", 1, 0},
		"GeoTIFF 1.0":           {0, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0.1, 0, 5}, 1, "", 1, 0},
		"a scale of 0":          {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{0, 0, 5}, 1, items, 0.3, 9},
		"a scale of NaN":        {1, []uint16{model, 1, projected, 32633, vertical, 5773}, []float64{math.NaN(), 0, 5}, 1, "", 1, 0},
	} {
		pixel, tie := []float64{10, 10}, []float64{0, 0, 0, 5e5, 5e6, 5}
		if c.z != nil {
			pixel, tie[2], tie[5] = append(pixel, c.z[0]), c.z[1], c.z[2]
		}
		dir := []uint16{1, 1, c.minor, uint16(len(c.keys) / 2)}
		for key := range slices.Chunk(c.keys, 2) {
			dir = append(dir, key[0], 0, 1, key[1])
		}
		xml := []byte("<GDALMetadata>" + c.items + "</GDALMetadata>\x00")

		bands := uint32(c.bands)
		entries := [][3]uint32{{256, 1, 1}, {257, 1, 1}, {258, bands, 8 | 8<<16}, {273, 1, 8}, {277, 1, bands}, {279, 1, bands}}
		types := map[int]uint16{2: 3}
		const tailAt = 8 + 2 + 10*12 + 4
		var tail []byte
		add := func(id uint32, typ uint16, n int, values any) {
			types[len(entries)] = typ
			entries = append(entries, [3]uint32{id, uint32(n), uint32(tailAt + len(tail))})
			tail, _ = binary.Append(tail, binary.LittleEndian, values)
		}
		add(33550, 12, len(pixel), pixel)
		add(33922, 12, len(tie), tie)
		add(34735, 3, len(dir), dir)
		add(42112, 2, len(xml), xml)
		f, err := geotiff.Open(context.Background(), memStore(t, "a", classicIFD(entries, types, tail)), "a", nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		img := f.Main()
		scale, ok := img.Scale(0)
		if !ok {
			scale = 1
		}
		if offset, _ := img.Offset(0); scale != c.scale || offset != c.offset {
			t.Errorf("%s: scale %v and offset %v, want %v and %v", name, scale, offset, c.scale, c.offset)
		}
		if _, ok := img.Scale(1); ok {
			t.Errorf("%s: a second band has a scale", name)
		}
	}
}

// GeoKeys that all refer to the same values don't multiply them. Open reads the
// two tags, which are far below the limits, and the image's first GeoKey call
// used to copy the doubles once per key: 8.6 GB for 16384 keys of 65535 values.
func TestSharedGeoKeyValuesDontAllocate(t *testing.T) {
	ctx := context.Background()
	const keys, count = 2048, 2048
	le := binary.LittleEndian
	const dirAt = 8 + 2 + 7*12 + 4
	const doublesAt = dirAt + 2*(4+4*keys)
	const pixelAt = doublesAt + 8*count
	tail := le.AppendUint16(nil, 1)
	for _, v := range []uint16{1, 0, keys} {
		tail = le.AppendUint16(tail, v)
	}
	for range keys {
		for _, v := range []uint16{geokeys.ProjStdParallel1, geokeys.TagDoubles, count, 0} {
			tail = le.AppendUint16(tail, v)
		}
	}
	tail = append(tail, make([]byte, 8*count+1)...)
	file := classicIFD([][3]uint32{
		{256, 1, 1}, {257, 1, 1}, {258, 1, 8}, {273, 1, pixelAt}, {279, 1, 1},
		{34735, 4 + 4*keys, dirAt}, {34736, count, doublesAt},
	}, map[int]uint16{5: 3, 6: 12}, tail)

	f, err := geotiff.Open(ctx, memStore(t, "a", file), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	img := f.Main()
	var dir *geokeys.Directory
	got := allocated(func() {
		dir = img.GeoKeys()
		img.EPSG()
		img.Transform()
		img.Metadata("")
	})
	if dir != nil || got > 1<<20 {
		t.Errorf("a %d-byte file whose %d keys share %d doubles: directory %v, %d bytes allocated", len(file), keys, count, dir != nil, got)
	}
}

// classicIFD builds a classic TIFF, little-endian, with one IFD at offset 8.
func classicIFD(entries [][3]uint32, types map[int]uint16, tail []byte) []byte {
	le := binary.LittleEndian
	out := []byte("II\x2a\x00\x08\x00\x00\x00")
	out = le.AppendUint16(out, uint16(len(entries)))
	for i, e := range entries {
		typ := uint16(4)
		if t, ok := types[i]; ok {
			typ = t
		}
		out = le.AppendUint16(out, uint16(e[0]))
		out = le.AppendUint16(out, typ)
		out = le.AppendUint32(out, e[1])
		out = le.AppendUint32(out, e[2])
	}
	out = le.AppendUint32(out, 0)
	return append(out, tail...)
}

// manyValues builds a classic TIFF, little-endian, of 70,000 bytes with a chain of
// IFDs from offset 8, one after the other. Each has n tags: a 1 x 1 strip and then
// tags 45004 and up, each a 5-byte value (one more than fits in the entry) at the
// offset value gives.
func manyValues(ifds, n int, value func(i int) uint32) []byte {
	le := binary.LittleEndian
	file := make([]byte, 70000)
	size := 2 + 12*n + 4
	for i := 8 + ifds*size; i < len(file); i++ {
		file[i] = byte(i % 251)
	}
	copy(file, "II")
	le.PutUint16(file[2:], 42)
	le.PutUint32(file[4:], 8)
	for k := range ifds {
		off := 8 + k*size
		le.PutUint16(file[off:], uint16(n))
		entry := func(i int, id, typ uint16, count, value uint32) {
			e := file[off+2+12*i:]
			le.PutUint16(e, id)
			le.PutUint16(e[2:], typ)
			le.PutUint32(e[4:], count)
			le.PutUint32(e[8:], value)
		}
		entry(0, 256, 3, 1, 1)     // ImageWidth
		entry(1, 257, 3, 1, 1)     // ImageLength
		entry(2, 273, 4, 1, 60000) // StripOffsets
		entry(3, 279, 4, 1, 1)     // StripByteCounts
		for i := 4; i < n; i++ {
			entry(i, uint16(45000+i), 1, 5, value(i))
		}
		if k < ifds-1 {
			le.PutUint32(file[off+size-4:], uint32(off+size))
		}
	}
	return file
}

// Open fetches the tag values of an IFD outside what it has read in merged
// requests, not one each, and merges only values at most 4 KiB apart, so a file
// can't make it read much more than its values.
func TestOpenMergesTagValues(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		n      int
		value  func(i int) uint32
		limits geotiff.Limits
		// Requests: the prefix, then the rest of the IFD if it is longer, and
		// the values.
		requests int
	}{
		// 4096 tags, MaxTags' default, whose values all lie at one offset past
		// the prefix and the IFD. Open made a request for each, 4095 in all.
		{"one offset", 4096, func(int) uint32 { return 60000 }, geotiff.Limits{}, 4},
		// A byte between values, as libtiff leaves to keep them at even offsets.
		{"adjacent", 1000, func(i int) uint32 { return uint32(20000 + 6*i) }, geotiff.Limits{}, 2},
		{"4 KiB apart", 14, func(i int) uint32 { return uint32(20000 + (4<<10+5)*(i-4)) }, geotiff.Limits{}, 2},
		{"farther apart", 14, func(i int) uint32 { return uint32(20000 + (4<<10+6)*(i-4)) }, geotiff.Limits{}, 11},
		// Reading the 3995 bytes between two values would go past MaxTagBytes.
		{"gap past MaxTagBytes", 6, func(i int) uint32 { return uint32(20000 + 4000*(i-4)) }, geotiff.Limits{MaxTagBytes: 1000}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := manyValues(1, tc.n, tc.value)
			st := &countingStore{Store: memStore(t, "f", file)}
			f, err := geotiff.Open(ctx, st, "f", &geotiff.Options{Limits: tc.limits})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("a %d-byte file with one IFD: Open made %d requests (warnings: %d)", len(file), st.count(), len(f.Warnings()))
			if st.count() != tc.requests {
				t.Errorf("Open made %d requests, want %d", st.count(), tc.requests)
			}
			tags := f.Main().Tags()
			if len(tags) != tc.n {
				t.Fatalf("%d tags, want %d", len(tags), tc.n)
			}
			for i, tag := range tags[4:] {
				off := tc.value(i + 4)
				if !bytes.Equal(tag.Bytes(), file[off:off+5]) {
					t.Fatalf("tag %d is %v, want %v", tag.ID, tag.Bytes(), file[off:off+5])
				}
			}
		})
	}
}

// Open stops at Limits.MaxRequests with ErrLimit, also where the request it
// refuses would only have ended the chain.
func TestOpenRequestBudget(t *testing.T) {
	ctx := context.Background()
	data, _ := testCOG(t)
	// A short prefix leaves each IFD to requests of its own.
	opts := &geotiff.Options{PrefixSize: 64}
	st := &countingStore{Store: memStore(t, "a.tif", data)}
	f, err := geotiff.Open(ctx, st, "a.tif", opts)
	if err != nil {
		t.Fatal(err)
	}
	n := st.count()
	if len(f.AllImages()) < 2 || n < 3 {
		t.Fatalf("%d IFDs in %d requests", len(f.AllImages()), n)
	}
	opts.Limits.MaxRequests = n
	if _, err := geotiff.Open(ctx, st, "a.tif", opts); err != nil {
		t.Errorf("%d requests allowed: %v", n, err)
	}
	for _, limit := range []int{n - 1, 1} {
		st.reset()
		opts.Limits.MaxRequests = limit
		f, err := geotiff.Open(ctx, st, "a.tif", opts)
		if !errors.Is(err, geotiff.ErrLimit) {
			t.Errorf("%d requests allowed: error %v", limit, err)
			if f != nil {
				t.Errorf("opened %d IFDs, warnings %q", len(f.AllImages()), f.Warnings())
			}
		}
		if st.count() != limit {
			t.Errorf("%d requests allowed: made %d", limit, st.count())
		}
	}

	// One request a value, past the budget.
	file := manyValues(1, 14, func(i int) uint32 { return uint32(20000 + 5000*(i-4)) })
	if _, err := geotiff.Open(ctx, memStore(t, "f", file), "f", &geotiff.Options{Limits: geotiff.Limits{MaxRequests: 5}}); !errors.Is(err, geotiff.ErrLimit) {
		t.Errorf("ten values apart with five requests allowed: %v", err)
	}
}

// A malicious file must get an error from a limit, not an allocation.
func TestLimits(t *testing.T) {
	ctx := context.Background()
	huge := classicIFD([][3]uint32{
		{256, 1, 1 << 30}, {257, 1, 1 << 30}, {258, 1, 8},
		{322, 1, 16}, {323, 1, 16}, {324, 1 << 30, 200}, {325, 1 << 30, 200},
	}, nil, nil)
	if _, err := geotiff.Open(ctx, memStore(t, "a", huge), "a", nil); !errors.Is(err, geotiff.ErrLimit) {
		t.Errorf("4 quadrillion tiles: %v", err)
	}

	// A tag claiming more bytes than the limit.
	big := classicIFD([][3]uint32{
		{256, 1, 16}, {257, 1, 16}, {258, 1, 8}, {273, 1, 8}, {279, 1, 8},
		{42112, 1 << 31, 100},
	}, map[int]uint16{5: 2}, nil)
	if _, err := geotiff.Open(ctx, memStore(t, "a", big), "a", nil); !errors.Is(err, geotiff.ErrLimit) {
		t.Errorf("a 2 GiB tag: %v", err)
	}

	// A small file allowed by Open whose read is too big.
	data, _ := testCOG(t)
	f, err := geotiff.Open(ctx, memStore(t, "a", data), "a", &geotiff.Options{Limits: geotiff.Limits{MaxDecodedBytes: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Main().Read(ctx, geotiff.Window{}, nil); !errors.Is(err, geotiff.ErrLimit) {
		t.Errorf("a read past the limit: %v", err)
	}
	if _, err := f.Main().Read(ctx, geotiff.Window{Width: 10, Height: 10}, nil); err != nil {
		t.Errorf("a read within the limit: %v", err)
	}

	f, err = geotiff.Open(ctx, memStore(t, "a", data), "a", &geotiff.Options{Limits: geotiff.Limits{MaxIFDs: 1}})
	if !errors.Is(err, geotiff.ErrLimit) {
		t.Errorf("more IFDs than the limit: %v", err)
	}
	_ = f
}

// Reads of bad windows and bands are errors.
func TestBadReads(t *testing.T) {
	ctx := context.Background()
	data, _ := testCOG(t)
	f, err := geotiff.Open(ctx, memStore(t, "a", data), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	img := f.Main()
	for _, w := range []geotiff.Window{
		{Col: -1, Width: 1, Height: 1},
		{Row: -1, Width: 1, Height: 1},
		{Width: 1001, Height: 1},
		{Width: 1, Height: 701},
		{Col: 999, Width: 2, Height: 1},
		{Col: math.MaxInt, Width: math.MaxInt, Height: 1},
		{Width: -1, Height: 1},
		{Width: 1},
	} {
		if _, err := img.Read(ctx, w, nil); err == nil {
			t.Errorf("no error for window %+v", w)
		}
	}
	if _, err := img.Read(ctx, geotiff.Window{}, &geotiff.ReadOptions{Bands: []int{1}}); err == nil {
		t.Error("no error for a band past the last")
	}
	if _, err := img.Read(ctx, geotiff.Window{}, &geotiff.ReadOptions{Bands: []int{}}); err == nil {
		t.Error("no error for no bands")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := img.Read(cancelled, geotiff.Window{}, nil); err == nil {
		t.Error("no error for a cancelled context")
	}
}

func TestAccessors(t *testing.T) {
	ctx := context.Background()
	data, _ := testCOG(t)
	f, err := geotiff.Open(ctx, memStore(t, "a", data), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	img := f.Main()
	if img.Width() != 1000 || img.Height() != 700 || img.Bands() != 1 || img.DataType() != "uint16" {
		t.Errorf("%d x %d x %d %s", img.Width(), img.Height(), img.Bands(), img.DataType())
	}
	if w, h := img.TileSize(); w != 256 || h != 256 || !img.Tiled() {
		t.Errorf("tile size %d x %d", w, h)
	}
	gt, ok := img.Transform()
	if !ok || gt != [6]float64{500000, 10, 0, 4000000, 0, -10} {
		t.Errorf("transform %v %v", gt, ok)
	}
	ov := img.Overviews()[0]
	gt, _ = ov.Transform()
	if gt[1] != 20 || gt[5] != -20 {
		t.Errorf("overview transform %v", gt)
	}
	if ov.Base() != img {
		t.Error("an overview's base is not its image")
	}
	if code, ok := ov.EPSG(); !ok || code != 32610 {
		t.Errorf("an overview's EPSG: %d %v", code, ok)
	}
	if v, ok := img.NoData(); !ok || v != 7 {
		t.Errorf("nodata %v %v", v, ok)
	}
	if m := img.Metadata(""); m["SOURCE"] != "test" || m["AREA_OR_POINT"] != "Area" {
		t.Errorf("metadata %v", m)
	}
	if s := f.Structural(); s["LAYOUT"] != "IFDS_BEFORE_DATA" || s["BLOCK_LEADER"] != "SIZE_AS_UINT4" {
		t.Errorf("structural %v", s)
	}
	if f.BigTIFF() || f.ByteOrder() != binary.LittleEndian || f.Key() != "a" {
		t.Errorf("%v %v %q", f.BigTIFF(), f.ByteOrder(), f.Key())
	}
	if len(f.Images()) != 1 || len(f.AllImages()) != 3 {
		t.Errorf("%d images, %d IFDs", len(f.Images()), len(f.AllImages()))
	}
	if !strings.Contains(fmt.Sprint(img.Tags()[0].Uints()), "1000") {
		t.Errorf("first tag %v", img.Tags()[0].Uints())
	}
}

// The writer escapes a UTF-8 byte-order mark as GDAL does, as the reference
// &#xFEFF;, and the reader reads it back as the same three bytes.
func TestMetadataNumericReference(t *testing.T) {
	ctx := context.Background()
	want := "\xef\xbb\xbfsurveyed"
	data := writeCOG(t, cog.Spec{
		Width: 16, Height: 16, Bands: 1, DataType: "uint8", BlockSize: 16,
		Overviews: cog.Overviews{Mode: cog.OverviewsNone},
		Metadata:  map[string]string{"NOTE": want},
	}, newMemSource(t, 16, 16, 1, "uint8"))
	f, err := geotiff.Open(ctx, memStore(t, "f.tif", data), "f.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := f.Main().Tag(geotiff.TagGDALMetadata)
	if item := `<Item name="NOTE">&amp;#xFEFF;surveyed</Item>`; !strings.Contains(tag.Text(), item) {
		t.Fatalf("GDAL_METADATA %q has no %q", tag.Text(), item)
	}
	if got := f.Main().Metadata("")["NOTE"]; got != want {
		t.Errorf("NOTE read back as %q, want %q", got, want)
	}
}

// Concurrent reads must be safe; run with -race.
func TestConcurrentReads(t *testing.T) {
	ctx := context.Background()
	data, src := testCOG(t)
	f, err := geotiff.Open(ctx, memStore(t, "a", data), "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			win := geotiff.Window{Col: i * 50, Row: i * 30, Width: 400, Height: 300}
			nd, err := f.Main().Read(ctx, win, &geotiff.ReadOptions{Concurrency: 4})
			if err != nil {
				t.Error(err)
				return
			}
			want, _ := src.Read(ctx, 0, win)
			if !bytes.Equal(nd.Data, want.Data) {
				t.Error("wrong pixels")
			}
		}()
	}
	wg.Wait()
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// allocated returns how many bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Small files that claim a lot must not make a reader allocate a lot.
func TestClaimsDontAllocate(t *testing.T) {
	ctx := context.Background()
	const limit = 2 << 20
	for name, data := range map[string][]byte{
		// A million tiles, whose arrays are short or missing.
		"tile arrays short": classicIFD([][3]uint32{
			{256, 1, 16000}, {257, 1, 16000}, {258, 1, 8},
			{322, 1, 16}, {323, 1, 16}, {324, 1, 0}, {325, 1, 0},
		}, nil, nil),
		// Arrays that claim a million entries past the end of the file.
		"tile arrays past the end": classicIFD([][3]uint32{
			{256, 1, 16000}, {257, 1, 16000}, {258, 1, 8},
			{322, 1, 16}, {323, 1, 16}, {324, 1 << 20, 1 << 30}, {325, 1 << 20, 1 << 30},
		}, nil, nil),
		// One tile that says it stores a terabyte.
		"a huge byte count": classicIFD([][3]uint32{
			{256, 1, 16}, {257, 1, 16}, {258, 1, 8},
			{322, 1, 16}, {323, 1, 16}, {324, 1, 8}, {325, 1, 0xffffffff},
		}, nil, nil),
		// A tag that claims more than the file holds.
		"a tag past the end": classicIFD([][3]uint32{
			{256, 1, 16}, {257, 1, 16}, {258, 1, 8},
			{322, 1, 16}, {323, 1, 16}, {324, 1, 8}, {325, 1, 8},
			{42112, 1 << 24, 1 << 30},
		}, map[int]uint16{7: 2}, nil),
		// Samples per pixel far past what a SHORT can hold.
		"too many samples": classicIFD([][3]uint32{
			{256, 1, 16}, {257, 1, 16}, {258, 1, 8}, {277, 1, 1 << 31},
			{322, 1, 16}, {323, 1, 16}, {324, 1, 8}, {325, 1, 8},
		}, nil, nil),
	} {
		st := memStore(t, "a", data)
		opts := &geotiff.Options{Limits: geotiff.Limits{MaxDecodedBytes: 1 << 20}}
		var f *geotiff.File
		var err error
		if got := allocated(func() { f, err = geotiff.Open(ctx, st, "a", opts) }); got > limit {
			t.Errorf("%s: Open allocated %d bytes", name, got)
		}
		if err != nil {
			continue
		}
		got := allocated(func() {
			for _, img := range f.AllImages() {
				img.Read(ctx, geotiff.Window{Width: 16, Height: 16}, nil)
			}
		})
		if got > limit {
			t.Errorf("%s: a small read allocated %d bytes", name, got)
		}
	}
}
