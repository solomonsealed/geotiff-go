# geotiff-go

A pure-Go GeoTIFF and Cloud Optimized GeoTIFF reader and writer. It has no cgo, so
it builds for `GOOS=js GOARCH=wasm`, `wasip1`, Cloudflare Workers and static
binaries.

- **Reads** classic TIFF and BigTIFF in both byte orders: tiles and strips, every
  IFD (overviews and masks), `int8` to `int64`, `uint8` to `uint64`, `float32` and
  `float64`, chunky and planar layouts, NONE, Deflate, LZW, PackBits, ZSTD and LZMA,
  predictors 2 and 3, GeoKeys, and GDAL's nodata and metadata tags. It reads from any
  [zarr-go](https://github.com/solomonsealed/zarr-go) store: local files, HTTP, S3,
  R2 and Workers bindings.
- **Writes** COGs in GDAL's layout, streaming, in bounded memory, to any output that
  can patch its start. Overviews are supplied by the caller or built with nearest,
  average or mode resampling.
- **Validates** COGs with a port of GDAL's `validate_cloud_optimized_geotiff.py`.

It is checked against GDAL, the way zarr-go is checked against zarr-python:

```
consistency: 1228 files, 1872 IFDs, 8720 block offsets and sizes, 1857 images and 5571 windows (20504268 pixels) identical, 37 masks identical, 9 files both refused, 5 reads both refused, 10 files refused by Go only as unsupported
consistency: 1142 files validated by both validators, 223 messages identical
consistency: 574 COGs written, 358 byte-identical to GDAL's, 216 value-identical, 574 passed both validators
consistency: 244 built overview levels compared, 244 identical
consistency: GeoKeys identical for 15446 EPSG codes
```

Those lines compare against GDAL 3.12.2, through rasterio 1.5.2 and rio-cogeo 7.0.4,
and GDAL's validator from GDAL 3.10.1. See [consistency](consistency/README.md).

```sh
go get github.com/solomonsealed/geotiff-go
```

## Reading

```go
import (
	geotiff "github.com/solomonsealed/geotiff-go"
	"github.com/solomonsealed/zarr-go/httpstore"
)

st := httpstore.NewS3(httpstore.S3Config{Bucket: "my-bucket", Region: "auto", Endpoint: r2, Anonymous: true}, nil)
f, err := geotiff.Open(ctx, st, "dem/10TET.tif", nil)

img := f.Main()                 // full resolution
img.Width(), img.Height(), img.Bands()
img.DataType()                  // "float32", as zarr-go names it
img.TileSize()                  // 512, 512
gt, ok := img.Transform()       // [6]float64 in GDAL's order
code, ok := img.EPSG()          // 32610, true
img.GeoKeys()                   // the parsed directory, for anything else
value, ok := img.NoData()       // NaN, true
ovs := f.Overviews(img)         // largest first
mask := img.Mask()              // the internal mask, or nil

nd, err := img.Read(ctx, geotiff.Window{Col: 1024, Row: 2048, Width: 512, Height: 512}, nil)
// nd is a *zarr.NDArray shaped (band, y, x), whatever the file's interleave.
```

`Open` makes one ranged request of 16 KiB, which holds every IFD of a file with
GDAL's layout. Other files take more: `Open` fetches an IFD's nearby tag values in
one request, and stops at `Limits.MaxRequests`, 4096 by default. A read then fetches
the tile offset and size arrays once, and only the tiles it touches, merging nearby
ones into one request. Of an uncompressed tile or strip it fetches only the rows of the
window.

A Worker may read URLs its users give it, so a malformed file gets an error, never a
panic or an allocation past `Options.Limits`. In WebAssembly the default limits fit a
Worker's 128 MB, because an allocation Go can't satisfy there kills the runtime.

## Writing

The caller supplies pixels by level and window:

```go
spec := cog.Spec{
	Width: 40000, Height: 40000, Bands: 1, DataType: "float32",
	BlockSize: 512, Compress: cog.Deflate, Level: 6, Predictor: cog.FloatingPoint,
	NoData: math.NaN(), EPSG: 32610, Transform: gt,
	Metadata:  map[string]string{"SOURCE": "icechunk-utm v2026.10"},
	Overviews: cog.Overviews{Resampling: cog.Average},
}
err = cog.Write(ctx, out, spec, src)
report, err := cog.Validate(ctx, st, "dem/10TET.tif", &cog.ValidateOptions{Full: true})
```

```go
// Source gives the writer pixels. Level 0 is full resolution. Levels returns the
// overview sizes the source can supply, or nil to have the writer build them.
type Source interface {
	Levels() []Size
	Read(ctx context.Context, level int, w geotiff.Window) (*zarr.NDArray, error)
}

// Output is forward-only, plus one patch of the reserved header region at the end.
type Output interface {
	io.Writer
	PatchStart(offset int, b []byte) error
}
```

`cog.NewImageSource` makes a `Source` from an open image, `cog.SpecFromImage` a `Spec`
from one, and `cog.NewFileOutput` an `Output` on a file. Optional interfaces add a
mask (`MaskSource`) and one-band reads (`BandSource`).

Option names and defaults follow GDAL's COG driver: 512-pixel tiles, LZW, no
predictor, and overviews used if supplied and otherwise built. There are two
exceptions, so that nothing silently differs from GDAL:

- **Overview resampling must be given** when overviews are built. GDAL's default is
  CUBIC, which this library doesn't have.
- **BigTIFF follows the worst-case size**, with tiles that don't compress. LZW makes
  those up to 41% larger, so with LZW a file is a BigTIFF from about 3 GB of pixels on,
  overviews included. GDAL's default doesn't choose BigTIFF for compressed output.

Supplied overviews are written as they are, as GDAL writes them, even when the smallest
is wider than a tile. `Overviews.Complete` builds the levels below it from that level,
until the smallest fits in one tile.

### Memory

Write reserves the header region, writes tiles in file order holding one row of tiles
at a time, then patches the header. If it must build overviews, it reads full
resolution once to build them into a temporary store (`Overviews.Temp`, memory by
default) and again to write it. Supplied overviews cost neither. Levels that
`Overviews.Complete` adds cost a second read of the smallest supplied level.

Measured with `internal/memcheck` in WebAssembly under Node, with a 64 MiB Go memory
limit, one tile encoded at a time and a stand-in for an R2 multipart upload. The
table reports peak memory Go obtained from the host across three runs per setup,
with Go 1.27.5 and Node 22.23.3 on linux/amd64.

| Write | Peak |
|---|---|
| 1.34 GiB COG, 23000 x 23000 `uint16`, NONE, supplied overviews, whole rows | 102 to 128 MiB |
| The same with `ReadTiles: 8` | 68 to 72 MiB |
| 12000 x 12000 `uint16`, Deflate, LZW or ZSTD, supplied, `ReadTiles: 8` | 61 to 77 MiB |
| 12000 x 12000 `uint16`, Deflate, overviews built with average, temp store outside Go, `ReadTiles: 8` | 75 to 77 MiB |
| 20000 x 8000 `float32`, Deflate, overviews built with average, temp store outside Go, `ReadTiles: 8` | 134 MiB |

In local `workerd` with R2 as the temporary store, the 20000-wide case reached
127 to 135 MiB of Wasm linear memory. A 14000-wide run under the same write
settings used 105 MiB, leaving more room for the rest of the Worker. Start
with the narrower size for this configuration. Cloudflare's 128 MB isolate
budget includes both Wasm memory and the JavaScript heap. [Workers memory limits](https://developers.cloudflare.com/workers/platform/limits/#memory)

Each level holds a row of its tiles while building, and the pass that feeds them
holds at least 64 rows of full resolution, so wide images use the most: `ReadTiles`
limits each read of the source and not what is held. The default temporary store is
memory: in a Worker, set `Overviews.Temp` to R2, which writes can share.

Reading a COG takes about 140 KB of gzipped WebAssembly on top of zarr-go, and writing
and validating about 315 KB more, of which 116 KB is the EPSG table.

## Packages

| Package | Contents |
|---|---|
| `geotiff` | `Open`, `File`, `Image`, window reads |
| `geotiff/codec` | The compression registry and the predictors |
| `geotiff/geokeys` | GeoKey directories, with GeoTIFF 1.0 and 1.1 names, and the keys GDAL writes for an EPSG code |
| `geotiff/cog` | `Write`, `Validate`, the layout planner |
| `geotiff/cog/overview` | Resampling, matched to GDAL |
| `cmd/geotiff` | A CLI: `info`, `validate`, `read`, `translate` |
| `examples/worker` | A Cloudflare Worker reading a COG from R2 |

## Validate a COG from the CLI

`geotiff validate` runs structural checks on HTTP, HTTPS, and S3 URLs by default.
Pass `-full` to also check tile order, leaders, and trailers where applicable.
Full validation can require roughly one request per tile on a remote file.
Local files default to full validation. Use `-full=false` for structural checks
on either input type, or `-q` to suppress the validation report.

## What it doesn't do

Reprojection, JPEG, WebP, LERC, JPEG XL, CCITT and old-style JPEG, odd bit depths,
16-bit floats, complex types, YCbCr, cubic and bilinear resampling, editing a COG in
place, palettes when writing, and vector data. A valid file it can't decode opens, and
its `Read` returns `ErrUnsupported`.

Byte-identical output needs a codec Go can match, so Deflate, ZSTD and LZMA tiles
differ from GDAL's in their bytes, and decode to the same values.

## Testing

`./scripts/check` runs CI's Ubuntu checks from any directory: gofmt,
`go mod tidy -diff`, `go vet`, the `js/wasm` and `wasip1/wasm` builds, and the tests
under the race detector, which replay the recorded GDAL answers. It needs no network or
Python and changes no files. The live comparison with GDAL is described in
[consistency](consistency/README.md). `examples/worker` is a module of its own, which
CI's `worker` job checks.

See [Contributing](CONTRIBUTING.md) for the review checklist, Worker checks,
and downstream release testing.

## Licence

MIT, copyright Lucas Bradley. The LZW and PackBits encoders and the floating-point
predictor are ports of libtiff and keep its notice in their files. `cog.Validate` is a
port of GDAL's validator, and `cog/overview` follows GDAL's resampling; GDAL is MIT.
`geokeys/epsg.txt.gz` holds values from the EPSG Dataset, under its
[terms of use](https://epsg.org/terms-of-use.html). Their notices are in
[THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).
