"""Offline checks of GLO-30 listing pagination and catalog serialization."""
import hashlib
import json
from pathlib import Path
import runpy
import unittest


collect = runpy.run_path(str(Path(__file__).with_name("glo30-catalog.py")))["collect"]


def page(stem, size, more):
    return f"""<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<IsTruncated>{str(more).lower()}</IsTruncated>
<Contents><Key>{stem}/{stem}.tif</Key><Size>{size}</Size>
<ETag>"opaque-{size}"</ETag><LastModified>2021-04-21T14:06:51.000Z</LastModified></Contents>
<Contents><Key>{stem}/metadata.xml</Key><Size>300</Size></Contents>
{'<NextContinuationToken>abc&amp;def</NextContinuationToken>' if more else ''}
</ListBucketResult>""".encode()


class CatalogTest(unittest.TestCase):
    def setUp(self):
        self.a = "Copernicus_DSM_COG_10_N01_00_E001_00_DEM"
        self.b = "Copernicus_DSM_COG_10_N00_00_E000_00_DEM"
        self.pages = {None: page(self.a, 12, True), "abc&def": page(self.b, 8, False)}

    def test_pagination_and_filter(self):
        data, summary = collect(self.pages.__getitem__)
        self.assertEqual(summary, dict(pages=2, object_entries=4, tile_count=2,
                                       source_bytes=20, inventory_bytes=len(data),
                                       sha256=hashlib.sha256(data).hexdigest()))
        rows = [json.loads(row) for row in data.splitlines()]
        self.assertEqual([row["key"] for row in rows], [f"{s}/{s}.tif" for s in (self.b, self.a)])
        self.assertEqual([row["etag"] for row in rows], ["opaque-8", "opaque-12"])
        self.assertEqual(rows[0]["lat"], 0)
        self.assertEqual(rows[0]["lon"], 0)
        canonical = "".join(json.dumps(row, sort_keys=True, separators=(",", ":")) + "\n"
                            for row in rows).encode()
        self.assertEqual(data, canonical)

    def test_refuse_incomplete_or_duplicate(self):
        for second in (page(self.b, 8, True), page(self.a, 12, False),
                       page(self.b, 8, True).replace(b"<NextContinuationToken>abc&amp;def</NextContinuationToken>", b"")):
            with self.subTest(second=second):
                self.pages["abc&def"] = second
                with self.assertRaises(ValueError):
                    collect(self.pages.__getitem__)


if __name__ == "__main__":
    unittest.main()
