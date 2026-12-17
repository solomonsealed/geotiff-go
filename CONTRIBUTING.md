# Contributing to geotiff-go

Report security issues privately using [SECURITY.md](SECURITY.md).

## Run the checks

Use Bash and the Go version in [go.mod](go.mod) or newer. Run the root checks from a clean checkout.

```sh
./scripts/check
```

The script runs formatting, module, vet, and WebAssembly build checks, then runs the tests with the race detector. The tests replay recorded GDAL answers with no Python or GDAL installation. The [in-memory COG round trip](example_test.go) writes overviews, reads back a window, and validates the result. Run it by itself with `GOWORK=off go test -run '^Example$' .`.

The [CI workflow](.github/workflows/ci.yml) runs short fuzz checks on pull requests. Its scheduled and manual GDAL job runs the live comparison. Use the [consistency instructions](consistency/README.md) to run that comparison locally or to regenerate and record fixtures.

Changes affecting WebAssembly or the Worker example should also pass the nested module checks. The example builds against the current checkout through its local GeoTIFF replacement.

```sh
(
  cd examples/worker
  export GOWORK=off
  go mod tidy -diff
  GOOS=js GOARCH=wasm go vet ./...
  ./build.sh
)
```

These commands build the example locally and report the Wasm size.

## Describe the change

State the sample type, tile or strip layout, masks, overviews, and resource limits that the change affects. For ranged reads, report the request count before and after. Describe what happens at EOF and what happens when transport fails. See [#3](https://github.com/solomonsealed/geotiff-go/issues/3) and [#4](https://github.com/solomonsealed/geotiff-go/issues/4) for background.

Target `main` for independent PRs. If a PR depends on another PR in this repository, target the parent branch and list the merge order. After the parent lands, recheck the base and diff and rerun the tests. For a cross-repository change, link the provider PR and test a fetchable tag or pseudo-version with `GOWORK=off`.

## Verify a release candidate

Record the candidate commit, Go version, platforms, dependency and migration notes, compatibility results, and a downstream test or why one does not apply. See the [release checklist](https://github.com/solomonsealed/geotiff-go/issues/10).

For the first release, call out the `geotiff validate` default for URLs. Scripts that relied on per-tile checks over HTTP or S3 should pass `-full` explicitly. See the [CLI examples and defaults](README.md#validate-a-cog-from-the-cli).

For changes that affect COG export, use a disposable [icechunk-utm](https://github.com/solomonsealed/icechunk-utm) checkout and set `candidate` to the proposed GeoTIFF tag or pushed commit SHA. From the UTM checkout, select and verify the candidate, then run the export round trip.

```sh
GOWORK=off go get "github.com/solomonsealed/geotiff-go@$candidate"
GOWORK=off go list -m github.com/solomonsealed/geotiff-go
GOWORK=off go test ./export -run '^TestExport$'
```
