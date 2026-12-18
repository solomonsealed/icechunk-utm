# Representative GLO-30 ingest measurements

The [capacity plan](copernicus-glo30-plan.md) counts nominal global candidates.
These bounded measurements for [#24](https://github.com/solomonsealed/icechunk-utm/issues/24)
exercise the published Copernicus source and a fresh local Icechunk repository
at both 1000- and 250-cell storage chunk sizes.

## Reproduce

```sh
UTM_GLO30_MEASURE=1 GOWORK=off go test ./consistency \
  -run '^TestGLO30Measurements$' -count=1 -v -timeout 30m
```

The [test](glo30_measure_test.go) pins the five source TIFF keys, ETags and
sizes from the 26,450-tile catalog (SHA-256
`60b9f981e63c88a2201b9ecacd8410d7eed5dc349886cea8a483fdd4335e0942`).
The source uses identity-checked range reads through `source/coghttp` against
the unsigned public AWS Open Data bucket. It selects small geographic
footprints in Kansas, the Dolomites, the Kvalsund strip overlap, the northern
Greenland UTM/UPS overlap and Antarctica's southern UPS cap. Both layouts use
the same geographic boxes, which select different complete chunk positions.
The real COG's pixel registration, masks and interpolation determine validity
throughout each selected chunk. This exercise does not stitch adjacent files.

For each combination the test creates a new local grid and a float32, 25 m,
EGM2008 layer with its default codec and manifest splitting. `DB.Ingest`
commits each selected zone and tags the result. `RebuildOverviews` builds all
four parent levels. The test enumerates actual pinned chunk references and
manifests at each level, reads all stored cells to count validity and verifies
a central 16 × 16 native read against the same original chunk-shaped source
fills. A fresh repository handle and a repeated read measure local reader
latency. The test retains the output only for the duration of the run.

The transport reserves at most 3,000 application range requests and 256 MiB
of requested bytes for the entire run, including validation. Requests that
fail still consume their reservation. The test is opt-in, and `scripts/check`
explicitly disables it so normal checks remain offline.

## Measured results

On 2026-12-18 UTC, Go 1.26.12, Linux amd64, the ordinary run passed in
41.84 seconds. The same ten cases passed with the race detector. All 70
per-zone/level entries (seven sample zones at five levels per layout) are
recorded in [the measurement JSON](copernicus-glo30-measurements.json).
Candidate and stored counts, valid-cell counts, encoded chunk bytes and
manifest counts matched exactly between the race and ordinary runs. Manifest
container sizes and timings can vary between runs.

The following percentages use the full raw candidate capacity (four bytes per
cell) as the denominator. This captures both sparse validity within chunks
and compression. Every native candidate in these deliberately selected
footprints held some valid data; global candidate-to-stored occupancy still
requires wider samples including wholly empty candidates.

| Region | Chunk side | Native stored / candidate | Native valid cells | Native encoded / raw | All-level encoded / raw | Manifests / bytes (all levels) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Kansas | 1000 | 1/1 | 100.0% | 57.65% | 15.54% | 5 / 815 |
| Kansas | 250 | 6/6 | 100.0% | 58.70% | 42.97% | 5 / 996 |
| Dolomites | 1000 | 1/1 | 100.0% | 65.28% | 17.69% | 5 / 817 |
| Dolomites | 250 | 6/6 | 100.0% | 67.18% | 41.99% | 5 / 1,057 |
| Kvalsund strip overlap | 1000 | 4/4 | 33.3% | 20.98% | 9.45% | 10 / 1,696 |
| Kvalsund strip overlap | 250 | 6/6 | 55.6% | 38.86% | 15.71% | 10 / 1,962 |
| Greenland cap overlap | 1000 | 4/4 | 15.7% | 0.09% | 0.06% | 10 / 1,732 |
| Greenland cap overlap | 250 | 8/8 | 51.0% | 0.30% | 0.22% | 10 / 4,183 |
| Antarctica | 1000 | 1/1 | 42.8% | 22.27% | 5.90% | 5 / 819 |
| Antarctica | 250 | 4/4 | 85.5% | 44.38% | 26.08% | 5 / 948 |

All-level raw capacity in a small rehearsal includes mostly empty coarse
chunks. Consequently the all-level fractions here cannot be applied directly
to a global dense pyramid. In particular, Greenland's small encoded values
can be inline chunk references stored in the manifests. The JSON records
these bytes separately from native chunk objects so they are counted once.
It also gives the actual local retained files and bytes, including repository
metadata and history and excluding the local filesystem lock.

## Requests, elapsed time and reads

| Region | Chunk side | Source GETs / requested MB | Native ingest (s) | Overview rebuild (s) | Cold / repeat local read (ms) |
| --- | ---: | ---: | ---: | ---: | ---: |
| Kansas | 1000 | 5 / 9.88 | 2.59 | 0.147 | 6.44 / 6.74 |
| Kansas | 250 | 13 / 29.58 | 4.66 | 0.032 | 1.09 / 0.82 |
| Dolomites | 1000 | 4 / 7.67 | 1.86 | 0.124 | 6.72 / 12.68 |
| Dolomites | 250 | 7 / 15.44 | 3.19 | 0.035 | 0.76 / 0.48 |
| Kvalsund strip overlap | 1000 | 17 / 15.34 | 4.95 | 0.331 | 4.69 / 4.25 |
| Kvalsund strip overlap | 250 | 11 / 9.87 | 2.86 | 0.056 | 1.38 / 0.81 |
| Greenland cap overlap | 1000 | 6 / 1.21 | 1.48 | 0.415 | 7.43 / 7.15 |
| Greenland cap overlap | 250 | 9 / 0.05 | 1.83 | 0.065 | 1.75 / 1.44 |
| Antarctica | 1000 | 3 / 2.92 | 2.36 | 0.157 | 7.12 / 5.59 |
| Antarctica | 250 | 5 / 5.84 | 2.60 | 0.029 | 1.10 / 0.75 |

Source request figures include opening the TIFF and ingest, but exclude the
later validation reads. The whole run reserved 100 range GETs and 131.74 MB
including validation (80 GETs and 97.80 MB for source opening and ingest).
The native elapsed time excludes initial repo/layer creation and source open.
The local counters measure calls to `Get`, `GetVersion` and `Put`, and the
associated bytes. They include metadata and commit writes but do not establish
R2 billed requests. The cold read includes reopening the repository, with an
empty repository cache but a warm OS cache. One repeat is taken, so the
figures illustrate the chunk-size tradeoff without establishing a latency
distribution. They are local filesystem results, not reader Worker timings.

The two dense examples show that reducing storage chunk size can increase
range requests even when it selects fewer raw cells. Reuse of overlapping
source reads and the final mixed-band catalog source must be included in a
global ingest rehearsal. The smaller chunks reduced the bytes read for this
small output window, at the cost of more chunk references. These samples
complement the capacity scenarios and the earlier R2 Kvalsund pilot.

The remaining measurements for #24 include full contiguous multi-tile
regions, a representative mix of empty candidates and complete manifest
partitions, the integrated bounded remote source, per-zone throughput and
Worker read latency on an authorized staging run, and the unavailable
historical AW3D30 run. A global reservation should use those measurements.
