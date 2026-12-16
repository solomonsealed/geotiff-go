// Package consistency holds the tests that check geotiff-go against GDAL. It has
// no code of its own; see README.md.
//
// The tests drive rasterio (with its bundled GDAL), rio-cogeo and GDAL's
// validate_cloud_optimized_geotiff.py through oracle.py, a JSON-lines server, and
// require that:
//
//   - a file GDAL refuses to open, Go refuses too;
//   - every pixel of every IFD reads identically, bit for bit, along with masks,
//     nodata, transforms, EPSG codes, metadata items and block offsets;
//   - a COG Go writes has GDAL's structure, passes both validators, and has
//     byte-identical tiles for NONE, LZW and PackBits;
//   - built overviews match GDAL's.
//
// Without a Python interpreter (GEOTIFF_PYTHON unset) the tests replay recordings
// of the oracle's answers, keyed by a hash of each request.
package consistency
