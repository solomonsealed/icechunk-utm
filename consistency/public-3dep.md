# Public 3DEP strip-edge comparison

[PR #46](https://github.com/solomonsealed/icechunk-utm/pull/46) first checked
the COPC source on a public 3DEP tile near the UTM 17|18 strip edge in
Virginia. This test makes that native comparison repeatable with local
input files. The small synthetic PDAL replay still runs in the ordinary
offline suite.

## Inputs

Create a scratch directory outside the checkout. From the [3DEP catalog
item](https://planetarycomputer.microsoft.com/api/stac/v1/collections/3dep-lidar-copc/items/USGS_LPC_VA_SouthamptonHenricoWMBG_2019_B19_18sth355135),
save the COPC asset as `tile.copc.laz` in that directory, signing its URL if
required. The test pins the 25,358,638-byte asset by SHA-256 and checks its
4,418,657-point LAS header.

Download the two real geoid grids, GEOID18 and EGM2008, from PROJ's CDN into
a subdirectory, for example:

```sh
probe_dir=/path/to/scratch
mkdir -p "$probe_dir/grids"
curl -fL https://cdn.proj.org/us_noaa_g2018u0.tif -o "$probe_dir/grids/us_noaa_g2018u0.tif"
curl -fL https://cdn.proj.org/us_nga_egm08_25.tif -o "$probe_dir/grids/us_nga_egm08_25.tif"
```

The recorder copies the needed grid nodes as small GTX files without
resampling. GEOID18 uses longitude 0–360° and EGM2008 uses −180–180°.
Both GTX files preserve the original values, their pixel-centre coordinates
and spacing. The recorder and Go test reject inputs with other hashes.

| Input | SHA-256 |
| --- | --- |
| `tile.copc.laz` | `86f550c5acbec48d55a9fa8377c6bf16cf3ce914477b75772654c006ee90e1ed` |
| `g2018u0.gtx` | `666d2c83f54960a0e35aa977cb7b27866d1d246c62a7d28ccda5d3ba0b574f2c` |
| `egm08_25.gtx` | `5c3c7e49009141bf26dc1a9f3efd77f2a1b2c98d24b6c2bbf0a3425bd9169ea5` |

## Record and replay

Use the Python environment from [requirements.txt](requirements.txt) (PROJ
9.8.1 in pyproj 3.8.0), and the PDAL 2.10.2 image pinned in [record.py](record.py).
From the repository root:

```sh
.venv/bin/python -B consistency/public_3dep.py "$probe_dir" --grids "$probe_dir/grids"
GOWORK=off UTM_3DEP_DIR="$probe_dir" go test ./consistency -run '^TestPublic3DEPStripEdgeMatchesPDAL$' -count=1 -v
```

If the two checked GTX crops are already in the scratch directory, omit
`--grids` to reuse them. PDAL's container runs with network access disabled.
The recorder uses `readers.copc`, PROJ's selected compound-CRS transformation
(`filters.projpipeline`, with epoch explicitly set to 2020.0), and
`writers.gdal`. It interprets the tile as NAD83(2011) / UTM 18N + NAVD88
(EPSG:6347+5703) and transforms into WGS 84 (G2296) / UTM plus EGM2008.
It records minimum height for ground points (classification 2) and count
of all returns at each zone's own 1 m lattice, using the default point
influence radius.

Go opens the whole tile with bounded-node reads through `copcsrc`, applies
the same datum and geoid model, and uses `Update` to commit both variables.
The test checks that the original datum, epoch and vertical reference were
retained for both patches in commit metadata. The Go output is in memory.

| Zone | Southwest origin (easting, northing) | Window | Expected valid heights |
| --- | --- | --- | --- |
| 17 | (763196, 4213962) m | 192 × 192 | 36,603 |
| 18 | (236611, 4213962) m | 192 × 192 | 36,621 |

Across all 73,728 cells, validity and counts must match exactly. Populated
heights must agree within 0.0001 m. In #46 and the repeated replay, the
maximum difference was approximately 0.00000382 m. The input and derived
reference arrays stay outside the checkout. Use `./scripts/check` for the
ordinary offline replay, which ignores `UTM_3DEP_DIR`.
