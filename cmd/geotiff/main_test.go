package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		Metadata:  map[string]string{"SOURCE": "test"},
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

func TestOpenStore(t *testing.T) {
	for _, c := range []struct{ in, key string }{
		{"https://example.com/a/b/c.tif", "c.tif"},
		{"http://example.com/c.tif", "c.tif"},
		{"s3://bucket/dir/c.tif", "dir/c.tif"},
		{"/tmp/x/c.tif", "c.tif"},
		{"c.tif", "c.tif"},
	} {
		st, key, err := openStore(c.in)
		if err != nil || st == nil || key != c.key {
			t.Errorf("%s: %v %q %v", c.in, st, key, err)
		}
	}
}
