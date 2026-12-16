package geotiff_test

import (
	"context"
	"math"
	"os"
	"testing"

	geotiff "github.com/solomonsealed/geotiff-go"
	zarr "github.com/solomonsealed/zarr-go"
	"github.com/solomonsealed/zarr-go/httpstore"
)

// TestLiveCopernicusDEM reads a public COG over HTTP: Copernicus DEM GLO-30 from
// s3://copernicus-dem-30m, Icechunk UTM's first candidate source. It needs the
// network, so it runs only with GEOTIFF_LIVE=1. The values were read with rasterio
// (GDAL 3.12.2) on 2026-10-31.
func TestLiveCopernicusDEM(t *testing.T) {
	if os.Getenv("GEOTIFF_LIVE") == "" {
		t.Skip("set GEOTIFF_LIVE=1 to read a COG over the network")
	}
	ctx := context.Background()
	base := "https://copernicus-dem-30m.s3.amazonaws.com/Copernicus_DSM_COG_10_N47_00_W122_00_DEM"
	http, err := httpstore.New(base, nil)
	if err != nil {
		t.Fatal(err)
	}
	st := &countingStore{Store: http}
	key := "Copernicus_DSM_COG_10_N47_00_W122_00_DEM.tif"
	f, err := geotiff.Open(ctx, st, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.count() != 1 {
		t.Errorf("Open made %d requests", st.count())
	}
	img := f.Main()
	if img.Width() != 3600 || img.Height() != 3600 || img.DataType() != "float32" {
		t.Errorf("%d x %d %s", img.Width(), img.Height(), img.DataType())
	}
	if code, ok := img.EPSG(); !ok || code != 4326 {
		t.Errorf("EPSG %d %v", code, ok)
	}
	gt, ok := img.Transform()
	if want := [6]float64{-122.00013888888888, 0.0002777777777777778, 0, 48.00013888888889, 0, -0.0002777777777777778}; !ok || gt != want {
		t.Errorf("transform %v %v, want %v", gt, ok, want)
	}
	if !img.PixelIsPoint() {
		t.Error("the file says PixelIsPoint")
	}
	if len(img.Overviews()) != 3 {
		t.Errorf("%d overviews, GDAL has 3", len(img.Overviews()))
	}
	st.reset()
	nd, err := img.Read(ctx, geotiff.Window{Col: 1000, Row: 1000, Width: 256, Height: 256}, nil)
	if err != nil {
		t.Fatal(err)
	}
	values, err := zarr.Convert[float32](nd)
	if err != nil {
		t.Fatal(err)
	}
	var lo, hi float32 = math.MaxFloat32, -math.MaxFloat32
	for _, v := range values {
		lo, hi = min(lo, v), max(hi, v)
	}
	t.Logf("elevations %.2f to %.2f m in %d requests", lo, hi, st.count())
	const want = "404e57ab04b57c3c2bbdffc4c8ef49fb902d50df5de57fb80987867ce93419ee"
	if got := sha256Hex(nd.Data); got != want {
		t.Errorf("pixels hash %s, rasterio's is %s", got, want)
	}
}
