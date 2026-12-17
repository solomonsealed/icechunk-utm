# Contributing to icechunk-utm

Use the Go version in [go.mod](go.mod). [SPEC.md](SPEC.md) is the grid contract,
and `space` is that document as code: changing the grid makes a new grid version,
not an edit. After the [quick start](README.md#quick-start), [`Example`](example_test.go#L16)
writes one patch across the 32|33 zone edge in one commit. Run it with
`go test -run '^Example$' .`.

## Run the checks

From a clean checkout, run the shared offline check.

```sh
./scripts/check
```

It checks formatting, module tidiness and vet, runs Go tests under the race
detector, and builds for `js/wasm` and `wasip1`, all with `GOWORK=off`. The suite
replays answers recorded from PROJ, `gdalwarp` and `gdaladdo`, so it needs no
Python, GDAL or network. Each live check skips unless its variable is set.
[Running](consistency/README.md#running) has their commands and how to re-record.
Explain any recording change in the PR.

- `UTM_PYTHON`, a Python with `consistency/requirements.txt`: icechunk-python,
  xarray and rioxarray read a Go-written repository, and PROJ places each cell.
  CI's `consistency` job runs it.
- `UTM_GDAL=1`, with GDAL 3.13 or later on the PATH: GDAL reads the grid, and
  validates `export`'s COGs and reads every level. CI's `gdal` job must pass on the
  pinned `ubuntu-full-3.13.4` image. Its `ubuntu-full-latest` leg, GDAL's nightly
  build, is experimental and can fail without failing the run.
- `UTM_LIVE=1` reads public data over the network: CTrees' repository on S3 and
  Copernicus DEM tiles. CI doesn't run it.

## Review a change

- For grid, update and read changes, state the zones, resolutions, axis order,
  units, fill and resampling rules affected, and check them against SPEC.md.
  Test a boundary case, such as a zone edge, the equator, or 84°N and 80°S. Have
  PROJ, GDAL or the Python stack read the changed output.
- For export and COG changes, run the GDAL checks with the pinned GDAL. Without
  it installed, run them in its image:

  ```sh
  CGO_ENABLED=0 GOOS=linux go test -c -o /tmp/utm-consistency.test ./consistency/
  docker run --rm -e UTM_GDAL=1 -v /tmp/utm-consistency.test:/t:ro \
    ghcr.io/osgeo/gdal:ubuntu-full-3.13.4 /t -test.run GDAL -test.v
  ```

- For Worker changes, give the WASM size before and after, raw and gzipped.
  `worker/build.sh` prints both. The [`wasm-size`](.github/workflows/wasm-size.yml)
  run on a PR shows its size as an annotation. `gh run view` shows the latest run
  on `main` to compare with. Compare sizes built with the same Go version.
- Tests never touch R2 or need cloud credentials. Use `storage.NewMemory` or
  `storage.NewLocal`.
- Target `main` for independent PRs. Target the parent branch for a dependent
  PR and say which PR merges first. After the parent lands, recheck the base,
  incremental diff, and tests. For changes spanning repos, link the provider
  PR, require a fetchable version of it, and test with `GOWORK=off`.

## Prepare a release candidate

Record the candidate commit, Go version, tested platforms, dependency and
migration notes, and compatibility results. Include a downstream check or
explain why one does not apply. For example, in a disposable copy of a consumer
such as geographyart-go, drop its `replace` of this module, require the
candidate's pseudo-version, and run its tests with `GOWORK=off`. Check an
exported window and its overviews with the pinned GDAL. `gdalinfo` lists the
overviews under the band.

```sh
go run ./cmd/icechunk-utm export ./world elevation -bbox -123.2,49.2,-123.0,49.3 -level 25m -o window.tif
docker run --rm -v "$PWD":/w -w /w ghcr.io/osgeo/gdal:ubuntu-full-3.13.4 sh -c \
  'python3 -m osgeo_utils.samples.validate_cloud_optimized_geotiff --full-check=yes window.tif && gdalinfo window.tif'
```

Staging runs, uploads and deployments ([worker](worker/README.md)) stay outside
normal review.
