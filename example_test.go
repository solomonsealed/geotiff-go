package geotiff_test

import (
	"context"
	"fmt"
	"log"

	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/geotiff-go/cog"
	zarr "github.com/solomonsealed/zarr-go"
)

// gradient is a cog.Source: it computes one band of uint16 for any window.
type gradient struct{ width, height int }

func (g gradient) Levels() []cog.Size { return nil } // the writer builds overviews

func (g gradient) Read(_ context.Context, _ int, w geotiff.Window) (*zarr.NDArray, error) {
	out := make([]byte, 2*w.Width*w.Height)
	for y := range w.Height {
		for x := range w.Width {
			v := w.Col + x + w.Row + y
			out[2*(y*w.Width+x)] = byte(v)
			out[2*(y*w.Width+x)+1] = byte(v >> 8)
		}
	}
	return &zarr.NDArray{
		Shape:    []uint64{1, uint64(w.Height), uint64(w.Width)},
		DataType: zarr.MustDataType("uint16"),
		Data:     out,
	}, nil
}

// Write a COG with built overviews, then read a window of it back.
func Example() {
	ctx := context.Background()

	var out cog.Buffer
	err := cog.Write(ctx, &out, cog.Spec{
		Width: 2000, Height: 1500, Bands: 1, DataType: "uint16",
		BlockSize: 256, Compress: cog.Deflate, Predictor: cog.Horizontal,
		EPSG: 32610, Transform: [6]float64{500000, 10, 0, 5000000, 0, -10},
		Overviews: cog.Overviews{Resampling: cog.Average},
	}, gradient{2000, 1500})
	if err != nil {
		log.Fatal(err)
	}

	st := zarr.NewMemoryStore()
	if err := st.Set(ctx, "dem.tif", out.Bytes()); err != nil {
		log.Fatal(err)
	}
	f, err := geotiff.Open(ctx, st, "dem.tif", nil)
	if err != nil {
		log.Fatal(err)
	}
	img := f.Main()
	code, _ := img.EPSG()
	fmt.Println(img.Width(), img.Height(), img.DataType(), code, len(img.Overviews()))

	nd, err := img.Read(ctx, geotiff.Window{Col: 100, Row: 200, Width: 2, Height: 1}, nil)
	if err != nil {
		log.Fatal(err)
	}
	values, err := zarr.Convert[uint16](nd)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(nd.Shape, values)

	report, err := cog.Validate(ctx, st, "dem.tif", &cog.ValidateOptions{Full: true})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(report.Valid(), report.Warnings)

	// Output:
	// 2000 1500 uint16 32610 3
	// [1 1 2] [300 301]
	// true []
}
