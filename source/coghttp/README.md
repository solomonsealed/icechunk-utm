# Remote Copernicus raster inputs

`coghttp.Open` provides a raster for a single catalog object. Supply the
HTTPS object URL, opaque strong ETag and exact byte length from the same
inventory. Use `source.RasterOptions` to declare the coordinate frame,
vertical datum for heights and zero-based band for a multiband image.
For a Copernicus DEM tile the frame is WGS 84 with EGM2008 heights.

```go
frame := space.Frame{Horizontal: space.WGS84, Vertical: "EGM2008"}
raster, err := coghttp.Open(ctx, coghttp.Object{
    URL:  tileURL,
    ETag: catalogETag,
    Size: catalogSize,
}, client, &source.RasterOptions{Frame: &frame})
```

The opener uses the existing Zarr HTTP object store, GeoZarr COG source
and raster implementation. Every GET carries the pinned `If-Match` and
an explicit finite Range. The transport verifies the strong response ETag,
the exact byte interval and total object size before reading the body. It
also bounds a chunked body to the expected byte count plus one, allowing the
store to detect excess data. A clipped range at the expected EOF retains the
store's normal `RangeError` behavior. Precondition failures, missing objects,
redirects, encoded responses and servers that ignore Range fail the read.
Error bodies and the values of signed URL query parameters are withheld from
errors. The caller can supply an HTTP transport and a timeout for the reads.
The package is separate so the other raster sources need no HTTP dependency.

A range may contain the entire contents of a tiny TIFF. No unranged GET or
fallback to a full-object GET is used. The ETag is an HTTP identity validator.
Record any required content SHA-256 separately. The caller remains responsible for
choosing a trusted HTTPS endpoint, retaining the input inventory, bounding
the total work and using the appropriate vertical datum.

## Validation

The offline tests open a generated tiled, multiband COG through a local TLS
server and fill several 25 m windows concurrently, including a nodata cell.
They also exercise a changed object after metadata has been opened, clipped
EOF ranges, band selection, absent or invalid ETags, incorrect range and
length headers and bodies, refusals, cancellation, and error redaction.

One real tile from the public Copernicus GLO-30 inventory was tested with
the same API, using its recorded identity:

- Object `Copernicus_DSM_COG_10_N70_00_E023_00_DEM/Copernicus_DSM_COG_10_N70_00_E023_00_DEM.tif`
  on `https://copernicus-dem-30m.s3.amazonaws.com`.
- Catalog ETag `32c7951a03959fd25f80fb37096d3a55`, 9,174,937 bytes.
- A 16 by 16 window at 25 m in zone 35, compared with the existing GDAL
  reference in `consistency/testdata/copernicus_N70_E023_35.bin`.
- 256 populated cells in both, exact validity agreement, maximum absolute
  elevation difference of 0.007264 m. Two range GETs requested 521,146 bytes.

Reproduce from the repository root. The live test uses public read-only HTTPS
and caps the sum of requested range lengths at 2 MiB and at most 32 requests.
The default suite skips this live test.

```sh
GOWORK=off go test -race ./source/coghttp
GOWORK=off UTM_LIVE=1 go test -race ./source/coghttp \
  -run '^TestPublicCopernicusPinned$' -v -count=1
```

This is the identity-pinned single-object input to a future bounded remote
mosaic ingest. The global tile routing, transaction driver, staging resources,
full ingest and release described in issue #24 remain separate work.
