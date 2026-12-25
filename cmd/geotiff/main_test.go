package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

type grid struct{ w, h int }

func (g grid) Levels() []cog.Size { return nil }

func (g grid) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	out := make([]byte, 2*w.Width*w.Height)
	for i := 0; i < len(out); i += 2 {
		out[i] = byte(i / 2)
	}
	return &zarr.NDArray{Shape: []uint64{1, uint64(w.Height), uint64(w.Width)}, DataType: zarr.MustDataType("uint16"), Data: out}, nil
}

// makeFile writes a COG to a temporary directory.
func makeFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.tif")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	spec := cog.Spec{
		Width: 600, Height: 400, Bands: 1, DataType: "uint16", BlockSize: 256,
		EPSG: 32610, Transform: [6]float64{500000, 10, 0, 4000000, 0, -10}, NoData: 9,
		Overviews: cog.Overviews{Resampling: cog.Nearest},
		Metadata:  map[string]string{"SOURCE": "test", "CAMPAIGN": "2026", "STATION": "a"},
	}
	if err := cog.Write(context.Background(), cog.NewFileOutput(f), spec, grid{600, 400}); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInfo(t *testing.T) {
	path := makeFile(t)
	var out bytes.Buffer
	if err := runInfo(context.Background(), []string{path}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"classic TIFF", "IFD 0", "600 x 400 x 1 uint16", "tiles of 256 x 256", "LZW", "EPSG:32610", "nodata 9", "GTModelTypeGeoKey", "IFD 1", "overview"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
	// The metadata items come in order of name.
	at := -1
	for _, item := range []string{"  AREA_OR_POINT=Area\n", "  CAMPAIGN=2026\n", "  SOURCE=test\n", "  STATION=a\n"} {
		i := strings.Index(out.String(), item)
		if i <= at {
			t.Errorf("%q at %d, after the item before it at %d, in:\n%s", item, i, at, out.String())
		}
		at = i
	}
	out.Reset()
	if err := runInfo(context.Background(), []string{"-json", path}, &out); err != nil {
		t.Fatal(err)
	}
	var info fileInfo
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if len(info.Images) != 3 || info.Images[0].EPSG != 32610 || info.Images[1].Role != "overview" {
		t.Errorf("%+v", info)
	}
	if err := runInfo(context.Background(), nil, &out); err == nil {
		t.Error("no error without a file")
	}
}

// The text form lists an image's metadata items by name. It used to list them
// in map order, so two runs on one file printed different text.
func TestInfoListsMetadataByName(t *testing.T) {
	info := fileInfo{
		ByteOrder: "LittleEndian",
		Images: []imageInfo{{
			Role: "image", Width: 1, Height: 1, Bands: 1, DataType: "uint8",
			Layout: "tiles", BlockWidth: 16, BlockHeight: 16, Interleave: "pixel",
			Compression: "NONE", Metadata: map[string]string{},
		}},
	}
	var want strings.Builder
	for i := range 16 {
		k := fmt.Sprintf("KEY_%02d", i)
		info.Images[0].Metadata[k] = "v"
		fmt.Fprintf(&want, "  %s=v\n", k)
	}
	for range 20 {
		var out bytes.Buffer
		printInfo(&out, info)
		if !strings.HasSuffix(out.String(), want.String()) {
			t.Fatalf("metadata not in order of name:\n%s", out.String())
		}
	}
}

func TestValidate(t *testing.T) {
	path := makeFile(t)
	var out bytes.Buffer
	code, err := runValidate(context.Background(), []string{path}, &out)
	if err != nil || code != 0 {
		t.Fatalf("%d %v: %s", code, err, out.String())
	}
	if !strings.Contains(out.String(), "is a valid cloud optimized GeoTIFF") || !strings.Contains(out.String(), "The size of all IFD headers") {
		t.Errorf("%s", out.String())
	}

	// A file that isn't a COG.
	bad := filepath.Join(t.TempDir(), "bad.tif")
	os.WriteFile(bad, []byte("not a tiff, not at all"), 0o644)
	out.Reset()
	code, err = runValidate(context.Background(), []string{bad}, &out)
	if err != nil || code != 1 || !strings.Contains(out.String(), "is NOT a valid") {
		t.Errorf("%d %v: %s", code, err, out.String())
	}
	out.Reset()
	code, err = runValidate(context.Background(), []string{"-q", bad}, &out)
	if err != nil || code != 1 || out.Len() != 0 {
		t.Errorf("%d %v: %s", code, err, out.String())
	}
}

func TestRead(t *testing.T) {
	path := makeFile(t)
	var out bytes.Buffer
	if err := runRead(context.Background(), []string{"-window", "10,20,5,4", path}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 2*5*4 {
		t.Errorf("%d bytes", out.Len())
	}
	outFile := filepath.Join(t.TempDir(), "out.bin")
	if err := runRead(context.Background(), []string{"-ifd", "1", "-o", outFile, path}, &out); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(outFile); err != nil || fi.Size() != 2*300*200 {
		t.Errorf("%v %v", fi, err)
	}
	if err := runRead(context.Background(), []string{"-ifd", "9", path}, &out); err == nil {
		t.Error("no error for a missing IFD")
	}
	for _, w := range []string{"1,2,3", "a,b,c,d"} {
		if err := runRead(context.Background(), []string{"-window", w, path}, &out); err == nil {
			t.Errorf("no error for window %q", w)
		}
	}
}

// lateFile takes every write and fails when it is closed, as a file on a network file
// system may when the disk is full.
type lateFile struct {
	bytes.Buffer
	err error
}

func (f *lateFile) Close() error { return f.err }

func TestReadReportsAFailedClose(t *testing.T) {
	in := makeFile(t)
	out := &lateFile{err: errors.New("no space left on device")}
	defer func(create func(string) (io.WriteCloser, error)) { createFile = create }(createFile)
	createFile = func(string) (io.WriteCloser, error) { return out, nil }
	if err := runRead(t.Context(), []string{"-o", "out.bin", in}, io.Discard); !errors.Is(err, out.err) {
		t.Errorf("read -o returned %v when the close failed", err)
	}
	if out.Len() != 2*600*400 {
		t.Errorf("%d bytes written", out.Len())
	}
}

func TestTranslate(t *testing.T) {
	in := makeFile(t)
	dir := t.TempDir()
	out := filepath.Join(dir, "out.tif")
	err := runTranslate(context.Background(), []string{"-compress", "deflate", "-predictor", "yes", "-blocksize", "128", in, out})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f, err := geotiff.Open(ctx, zarr.NewLocalStore(dir), "out.tif", nil)
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := f.Main().TileSize(); w != 128 {
		t.Errorf("tile size %d", w)
	}
	if f.Main().Compression() != 8 || f.Main().Predictor() != 2 {
		t.Errorf("compression %d predictor %d", f.Main().Compression(), f.Main().Predictor())
	}
	if code, ok := f.Main().EPSG(); !ok || code != 32610 {
		t.Errorf("EPSG %d", code)
	}
	if m := f.Main().Metadata(""); m["SOURCE"] != "test" {
		t.Errorf("metadata %v", m)
	}

	// A bad option leaves no file behind.
	bad := filepath.Join(dir, "bad.tif")
	if err := runTranslate(ctx, []string{"-compress", "jpeg", in, bad}); err == nil {
		t.Error("no error for JPEG")
	}
	if _, err := os.Stat(bad); err == nil {
		t.Error("a failed translate left a file")
	}
	if err := runTranslate(ctx, []string{"-bigtiff", "maybe", in, bad}); err == nil {
		t.Error("no error for a bad -bigtiff")
	}
	if err := runTranslate(ctx, []string{in}); err == nil {
		t.Error("no error without OUT")
	}
}

// A translate that fails, or that is given its input as its output, leaves every
// file that was there before it as it was, and nothing else beside them.
func TestTranslateKeepsExistingFiles(t *testing.T) {
	ctx := t.Context()
	in := makeFile(t)
	source, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	valid := func(t *testing.T, path string) {
		t.Helper()
		if code, err := runValidate(ctx, []string{"-q", path}, io.Discard); code != 0 || err != nil {
			t.Errorf("%s fails validation (%d, %v)", filepath.Base(path), code, err)
		}
	}
	holds := func(t *testing.T, path string, want []byte) {
		t.Helper()
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s holds %d bytes, not the %d it had (%v)", filepath.Base(path), len(got), len(want), err)
		}
	}
	names := func(t *testing.T, dir string, want ...string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("the directory holds %v, not %v", got, want)
		}
	}

	t.Run("failures", func(t *testing.T) {
		dir := t.TempDir()
		out := filepath.Join(dir, "out.tif")
		previous := []byte("previous export")
		if err := os.WriteFile(out, previous, 0o600); err != nil {
			t.Fatal(err)
		}
		// The tiles at the end of this copy are missing, so the write fails part way.
		cut := filepath.Join(dir, "cut.tif")
		if err := os.WriteFile(cut, source[:len(source)/2], 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"-compress", "jpeg", in, out}, {cut, out}, {cut, cut}} {
			if err := runTranslate(ctx, args); err == nil {
				t.Errorf("translate %v succeeded", args)
			}
		}
		holds(t, out, previous)
		holds(t, cut, source[:len(source)/2])
		names(t, dir, "cut.tif", "out.tif")
	})

	t.Run("replaces", func(t *testing.T) {
		dir := t.TempDir()
		out := filepath.Join(dir, "out.tif")
		if err := os.WriteFile(out, []byte("previous export"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := runTranslate(ctx, []string{in, out}); err != nil {
			t.Fatal(err)
		}
		valid(t, out)
		if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("the replaced file's mode is %v (%v)", fi.Mode(), err)
		}
		names(t, dir, "out.tif")
	})

	t.Run("same path", func(t *testing.T) {
		in := makeFile(t)
		if err := runTranslate(ctx, []string{in, in}); err != nil {
			t.Fatal(err)
		}
		valid(t, in)
		names(t, filepath.Dir(in), "in.tif")
	})

	// Another name for the input gets the copy, and the input stays as it was.
	t.Run("hard link", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "alias.tif")
		if err := os.Link(in, out); err != nil {
			t.Skip(err)
		}
		if err := runTranslate(ctx, []string{in, out}); err != nil {
			t.Fatal(err)
		}
		holds(t, in, source)
		valid(t, out)
	})

	// A link is followed, so one to the input is the same path again.
	t.Run("symbolic link", func(t *testing.T) {
		in := makeFile(t)
		out := filepath.Join(t.TempDir(), "alias.tif")
		if err := os.Symlink(in, out); err != nil {
			t.Skip(err)
		}
		if err := runTranslate(ctx, []string{"-blocksize", "128", in, out}); err != nil {
			t.Fatal(err)
		}
		valid(t, in)
		if fi, err := os.Lstat(out); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link is now %v (%v)", fi.Mode(), err)
		}
		f, err := open(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if w, _ := f.Main().TileSize(); w != 128 {
			t.Errorf("the link's target was not rewritten: its tiles are %d wide", w)
		}
		names(t, filepath.Dir(in), "in.tif")
		names(t, filepath.Dir(out), "alias.tif")
	})
}

// A file whose chain of IFDs is cut short opens with a warning and without its
// overviews. translate does not write a copy of what is left unless it is told to.
func TestTranslateStopsAtWarnings(t *testing.T) {
	ctx := t.Context()
	data, err := os.ReadFile(makeFile(t))
	if err != nil {
		t.Fatal(err)
	}
	// The first IFD's offset to the next one is after its 12-byte entries.
	first := binary.LittleEndian.Uint32(data[4:])
	next := first + 2 + 12*uint32(binary.LittleEndian.Uint16(data[first:]))
	binary.LittleEndian.PutUint32(data[next:], uint32(len(data))+1000)
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.tif"), filepath.Join(dir, "out.tif")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := open(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Warnings()) == 0 || len(f.Main().Overviews()) != 0 {
		t.Fatalf("the cut file opened with warnings %q and %d overviews", f.Warnings(), len(f.Main().Overviews()))
	}

	if err := runTranslate(ctx, []string{in, out}); err == nil || !strings.Contains(err.Error(), "-ignore-warnings") {
		t.Errorf("translate without the flag: %v", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("the refused translate wrote a file")
	}
	if err := runTranslate(ctx, []string{"-ignore-warnings", "-resampling", "nearest", in, out}); err != nil {
		t.Fatal(err)
	}
	if _, err := open(ctx, out); err != nil {
		t.Error(err)
	}
}

// A palette's colours can't be written, so translate refuses the file.
func TestTranslateRefusesAPalette(t *testing.T) {
	data, err := os.ReadFile(makeFile(t))
	if err != nil {
		t.Fatal(err)
	}
	// The Photometric entry: tag 262, a SHORT, one value, MinIsBlack.
	i := bytes.Index(data, []byte{0x06, 0x01, 3, 0, 1, 0, 0, 0, geotiff.PhotometricMinIsBlack, 0})
	if i < 0 {
		t.Fatal("no Photometric entry")
	}
	data[i+8] = geotiff.PhotometricPalette
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in.tif"), filepath.Join(dir, "out.tif")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runTranslate(t.Context(), []string{in, out}); !errors.Is(err, geotiff.ErrUnsupported) {
		t.Errorf("translate of a palette: %v", err)
	} else if !strings.Contains(err.Error(), "unsupported TIFF feature: a palette") {
		t.Errorf("translate diagnostic: %v", err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("the refused translate wrote a file")
	}
}

func TestOpenStore(t *testing.T) {
	for _, c := range []struct{ in, key, scheme string }{
		{"https://example.com/a/b/c.tif", "c.tif", "https"},
		{"http://example.com/c.tif", "c.tif", "http"},
		{"https://example.com/dem/a%20b.tif?versionId=123", "a b.tif", "https"},
		{"s3://bucket/dir/c.tif", "dir/c.tif", "s3"},
		{"/tmp/x/c.tif", "c.tif", ""},
		{"c.tif", "c.tif", ""},
		{"s3", "s3", ""},
	} {
		st, key, err := openStore(c.in)
		if err != nil || st == nil || key != c.key {
			t.Errorf("%s: %v %q %v", c.in, st, key, err)
		}
		if got := inputScheme(c.in); got != c.scheme {
			t.Errorf("%s: scheme %q, want %q", c.in, got, c.scheme)
		}
	}
}

func TestHTTPFileStorePreservesURL(t *testing.T) {
	for _, tc := range []struct {
		uri     string
		sidecar string
	}{
		{"/dem/plain.tif", "/dem/plain.tif.ovr"},
		{"/dem/tile.tif?versionId=123", ""},
		{"/dem/a%2fb%20c.tif?signature=ab%2Bc&versionId=123", ""},
		{"/dem/a%2fb%20c.tif", "/dem/a%2fb%20c.tif.ovr"},
	} {
		t.Run(tc.uri, func(t *testing.T) {
			requests := make(chan string, 3)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- r.RequestURI
				http.ServeContent(w, r, "tile.tif", time.Time{}, strings.NewReader("abc"))
			}))
			defer srv.Close()
			st, key, err := openStore(srv.URL + tc.uri)
			if err != nil {
				t.Fatal(err)
			}
			r := zarr.ByteRange{Offset: 1, Length: 1}
			data, ok, err := st.Get(t.Context(), key, r)
			if err != nil || !ok || string(data) != "b" {
				t.Fatalf("object read: %q, %t, %v", data, ok, err)
			}
			if got := <-requests; got != tc.uri {
				t.Fatalf("request URI = %q, want %q", got, tc.uri)
			}
			_, ok, err = st.Get(t.Context(), key+".ovr", r)
			if err != nil || ok != (tc.sidecar != "") {
				t.Fatalf("sidecar present = %t, error = %v", ok, err)
			}
			if ok {
				if got := <-requests; got != tc.sidecar {
					t.Fatalf("sidecar URI = %q, want %q", got, tc.sidecar)
				}
			} else if len(requests) != 0 {
				t.Fatal("requested a sidecar for a URL with a query")
			}
		})
	}
}
