# v0.1.0

- Read GeoTIFFs from local files and zarr-go stores. Read windows and bands, access
  overviews and masks, and inspect GeoKeys, transforms, nodata, and metadata.
- Write and validate Cloud Optimized GeoTIFFs with `cog.Write` and `cog.Validate`.
  Supply overviews or generate them with the writer's resampling options.
- Use `geotiff info`, `validate`, `read`, and `translate` from the CLI. Validation
  defaults to full checks for local paths and structural checks for HTTP, HTTPS,
  and S3 URLs. Pass `-full` to check tile layout on a remote file. The library API
  takes the mode through `cog.ValidateOptions`.
- Match unsupported features with `errors.Is(err, geotiff.ErrUnsupported)`. The
  diagnostic starts with `codec: unsupported TIFF feature` and names the feature.
- Average overviews fuse multiply-adds on arm64 by default for float64, int64,
  and uint64. Results match the recorded GDAL arm64 corpus. The x86-64 default
  rounds the multiply and add separately and still awaits a live GDAL comparison.
  Set `cog.Overviews.FusedArithmetic` explicitly for the same arithmetic on both.
- Requires Go 1.26 and zarr-go v0.3.0. See the
  [consistency suite](consistency/README.md) for the GDAL versions and coverage.
