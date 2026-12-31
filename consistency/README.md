# Consistency with GDAL

The tests in this directory check that geotiff-go and GDAL agree on everything they
both support. They drive rasterio with its bundled GDAL (3.12.2), rio-cogeo, and
GDAL's own `validate_cloud_optimized_geotiff.py` through `oracle.py`, a small
JSON-lines server, and require that:

- **both succeed or both fail**: a file GDAL refuses to open, Go refuses too, and a
  read GDAL can't finish, Go can't either. Two differences are on purpose. When the data
  of a Deflate block goes on past the block and then breaks off or has a wrong checksum,
  Go returns an error. GDAL returns the block, whose pixels are mostly wrong. And from
  an uncompressed file that was cut off, Go reads every window whose rows are there.
  GDAL does so only if the image is in one strip;
- **reads are identical**: every pixel of every IFD, bit for bit, NaN payloads
  included, with masks, nodata, transforms, EPSG codes, metadata items and the offset
  and size of every block;
- **written files match GDAL's**: for the same pixels and options, the same IFD order,
  the same tags and values apart from offsets and counts, the same ghost area, and
  tiles in the same order. Whole files are byte-identical for NONE, LZW and PackBits
  without a mask. With a mask, whose tiles are always Deflate, the imagery tiles are.
  With Deflate, ZSTD and LZMA, each file decodes to the same values as GDAL's;
- **validators pass**: every Go-written file passes
  `validate_cloud_optimized_geotiff.py` with its full check and
  `rio cogeo validate --strict`, and GDAL reports `LAYOUT=COG`;
- **validators agree**: `cog.Validate` and GDAL's script report the same warnings and
  errors, word for word, on every file in the corpus;
- **overviews match**: nearest, average and mode, on every data type, with nodata,
  masks and alpha bands.

## Running

```sh
python3.13 -m venv .venv
.venv/bin/pip install -r consistency/requirements.txt
GEOTIFF_PYTHON=.venv/bin/python GEOTIFF_GDAL_PYTHON=$(brew --prefix)/bin/python3.13 go test ./consistency/ -timeout 30m
```

`GEOTIFF_GDAL_PYTHON` names an interpreter with GDAL's own Python bindings. They don't
come with rasterio, and the two copies of GDAL can't share a process, so the oracle
runs the validator in a helper. Without it, the live tests that need the validator
skip.

A run takes about two minutes, nearly all of it `TestEPSGTable`, and ends with:

```
consistency: live, against oracle.py
consistency: 1241 files, 1914 IFDs, 8903 block offsets and sizes, 1899 images and 5697 windows (20908711 pixels) identical, 43 masks identical, 9 files both refused, 5 reads both refused, 10 files refused by Go only as unsupported
consistency: 1155 files validated by both validators, 223 messages identical
consistency: 587 COGs written, 369 byte-identical to GDAL's, 218 value-identical, 587 passed both validators
consistency: 264 built overview levels compared, 264 identical
consistency: GeoKeys identical for 15446 EPSG codes
```

Without `GEOTIFF_PYTHON` the same tests replay `testdata/recordings.jsonl.gz`, keyed by
a hash of each request, so they need neither Python nor GDAL. The temporary directory
that holds the files is left out of the key, and the oracle's answers call it `ROOT`
where GDAL's errors quote a path, so recording the same corpus twice gives the same
file. A validator's answer about a Go-written file is keyed by the file's hash. If a Go
compressor's output changes, for example on another processor, that answer isn't
recorded and the check is left out, and the other comparisons of that file still run.
`testdata/summary.txt` holds the lines the recorded run ended with. On arm64 macOS,
where the recordings were made, a replay of every test that ends with other lines
fails; elsewhere it prints both. After changing the corpus or the oracle, regenerate
and re-record:

```sh
.venv/bin/python consistency/gencorpus.py
GEOTIFF_PYTHON=.venv/bin/python GEOTIFF_GDAL_PYTHON=... go test ./consistency/ -timeout 30m -geotiff.record
```

`gen_epsg.py` regenerates the table of GeoKeys in `geokeys/epsg.txt.gz` in the same way.

## The corpus

`gencorpus.py` writes `testdata/corpus.zip`, 1241 files and 12 MB, with what made each
file in its `manifest.json`:

| Files | What they vary |
|---|---|
| `m_*` | Data type x compression x predictor x layout (strips, tiles, COG) x interleave, with byte order and BigTIFF rotating through them |
| `cogov_*` | COGs with overviews, for every data type, compression and predictor, and in both interleaves |
| `cogcrs_*`, `coggeo_*`, `cogmeta_*`, `cogbands_*`, `cognd_*`, `cogblock_*`, `coglevel_*`, `cogovr_*` | What a `Spec` can ask for: CRSs, also with heights, GeoTIFF 1.1, rotated and south-up transforms, pixel-is-point with and without a CRS, metadata, photometric, nodata formats, block sizes, levels, overview modes, a side over 65535 |
| `ov_*` | Built overviews: every data type and method, odd sizes, nodata, masks, alpha, band interleave |
| `sparse_*` | Tiles never written, which read as nodata, including 64-bit values a double can't hold |
| `mask_*`, `cogmask_*` | Internal masks |
| `geo_*`, `meta_*` | Georeferencing and metadata as GDAL's GTiff driver writes them. `geo_no_raster_type.tif` is changed by hand: its GeoKeys have no raster type |
| `riocogeo_*`, `exporter_geotiff.tif` | Other writers: rio-cogeo, and a Python copy of the Icechunk exporter's encoder |
| `edge_*` | Files changed by hand: bad headers, IFD loops, truncation, zeroed tiles, old-style LZW, FillOrder 2, predictor tags where they mean nothing |
| `unsupported_*` | Valid files this library refuses clearly: JPEG, LERC, CCITT, odd bit depths |
| `val_*` | Files that each break one rule of GDAL's validator |

## What the comparison found

Things GDAL does that no document says, and that this library now does too:

- **The block arrays can start on an odd offset.** libtiff appends them at the end of
  the file, after the last tag value, with no padding.
- **Overview tiles are 128 pixels unless the block size is a power of two from 64 to
  4096**, whatever `BLOCKSIZE` says.
- **Byte counts are SHORT, LONG or LONG8** by the uncompressed tile size and the
  compression, not by the actual sizes, and a single tile's are always wide.
- **Metadata values are escaped twice** when written and unescaped twice when read.
- **The scale and offset of one band with a vertical CRS are in the location tags**, as
  the Z values of `ModelPixelScale` and `ModelTiepoint`, and not in `GDAL_METADATA`. GDAL
  finds them there only with GeoTIFF 1.1 keys, so with 1.0 keys this library leaves them
  in `GDAL_METADATA`.
- **Overview IFDs carry `GDAL_NODATA`, except for `int64` and `uint64`.**
- **A `float32` file's nodata value is rounded to `float32`** when GDAL reads the tag, so
  that it equals the pixels: `1e39` is infinity. An empty tag is no value, and a text that
  is no number is 0.
- **Mode resampling treats signed integers as unsigned**, so with a negative nodata
  value a window with no valid pixel reads as 0, not nodata. Floats do the same with a
  NaN nodata value.
- **A mask or a nodata value goes before an alpha band** when overviews are built. The
  alpha band is then its own mask: where it is 0 as a byte, it is left out of its own
  average or mode.
- **Four plain `uint8` bands are written as RGB with an alpha band.** `COLORINTERP`
  items say what the bands are, and they go before the tags.
- **libtiff's LZMA streams use a delta filter** in front of LZMA2, which the stream
  reader in `github.com/ulikunitz/xz` refuses. `codec` reads the `.xz` container itself.
- **The old `SubfileType` tag means nothing** to libtiff, and so to GDAL.
- **A GRS80 inverse flattening differs in its last bits** depending on how GDAL got the
  CRS: `cog.Spec.EPSG` gives what it writes for an EPSG code directly, and a COG made
  from a GeoTIFF of that CRS can hold a neighbouring value.

## Average in the last bits

GDAL's arm64 wheels are built with fused multiply-adds, and Go's arithmetic is exact
about what it rounds. The corpus comes from an arm64 wheel. `Overviews.FusedArithmetic`
chooses, and by default it follows the processor: fused on arm64 and not elsewhere.

- Fused, every built level is bit-identical to GDAL's. `TestOverviewsMatchGDAL` sets
  it, and requires that on every processor.
- Not fused, multiply-adds round twice. All types up to 32 bits and `uint64` are still
  identical on the corpus. `float64` differs by up to 4 ULPs and `int64` by a relative
  4.4e-16. `TestAverageWithoutFusing` records those limits.
- **x86-64 builds were not compared at this GDAL version.** An x86-64 wheel of GDAL
  3.9.3 matched neither mode exactly on `float64` and `int64`. Its differences may come
  from the version as well as the processor, so it is not known which mode is closer to
  GDAL's x86-64 builds.

Go's compiler also fuses across statements on arm64, unless a conversion stops it. The
kernels convert every product, so with a given setting they compute the same on every
processor.

## Also checked

`GEOTIFF_LIVE=1 go test . -run TestLiveCopernicusDEM` reads a Copernicus DEM tile over
HTTP and compares a window with rasterio's. `examples/worker` reads a COG from R2 in
`workerd`, and `internal/memcheck` measures memory.
