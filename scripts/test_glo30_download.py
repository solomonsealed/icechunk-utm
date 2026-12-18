"""Offline resumable download checks with a fake identity-pinned response."""
import contextlib
import email.message
import hashlib
import io
import json
from pathlib import Path
import runpy
import tempfile
import threading
import unittest
from unittest import mock
import urllib.error


m = runpy.run_path(str(Path(__file__).with_name("glo30-download.py")))


def tile(lat, data):
    stem = f"Copernicus_DSM_COG_10_N{lat:02d}_00_E001_00_DEM"
    return dict(key=f"{stem}/{stem}.tif", size=len(data), etag=f"opaque-{lat}",
                modified="2022-05-09T14:45:47.000Z", lat=lat, lon=1)


class Response(io.BytesIO):
    status = 200

    def __init__(self, data, size, tag):
        super().__init__(data)
        self.headers = email.message.Message()
        self.headers["Content-Length"] = str(size)
        self.headers["ETag"] = '"' + tag + '"'


class DownloadTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.data = [b"first synthetic object", b"second synthetic object"]
        self.tiles = [tile(i, data) for i, data in enumerate(self.data)]
        self.raw = b"".join(m["canonical"](t) for t in self.tiles)
        self.calls = []
        self.catalog = self.root / "input.jsonl"
        self.catalog.write_bytes(self.raw)

    def tearDown(self):
        self.tmp.cleanup()

    def open(self, req, timeout):
        key = req.full_url.removeprefix(m["ENDPOINT"])
        index = next(i for i, t in enumerate(self.tiles) if t["key"] == key)
        self.assertEqual(req.get_method(), "GET")
        self.assertEqual(req.get_header("If-match"), '"' + self.tiles[index]["etag"] + '"')
        self.assertEqual(req.get_header("Accept-encoding"), "identity")
        self.calls.append(key)
        return Response(self.data[index], len(self.data[index]), self.tiles[index]["etag"])

    def run_download(self, opener=None):
        with contextlib.redirect_stdout(io.StringIO()):
            return m["run_download"](self.root, self.raw, self.tiles,
                sum(t["size"] for t in self.tiles), 2, 0, 1, 1,
                threading.Event(), opener or self.open)

    def test_catalog_and_resume(self):
        raw, tiles, size = m["read_catalog"](self.catalog, hashlib.sha256(self.raw).hexdigest())
        self.assertEqual((raw, tiles, size), (self.raw, self.tiles, sum(map(len, self.data))))
        first = self.run_download()
        self.assertEqual(len(self.calls), 2)
        records = [json.loads(line) for line in first.splitlines()]
        self.assertEqual(records, [dict(key=t["key"], size=t["size"], etag=t["etag"],
                                         sha256=hashlib.sha256(data).hexdigest())
                                   for t, data in zip(self.tiles, self.data)])
        self.assertEqual((self.root / "downloads.jsonl").read_bytes(), first)
        # Simulate interruption after a durable checkpoint but before the
        # final filename publication. It must verify and rename the .part.
        target = self.root / "tiles" / self.tiles[0]["key"]
        target.rename(target.with_name(target.name + ".part"))
        self.assertEqual(self.run_download(), first)
        self.assertEqual(len(self.calls), 2)
        self.assertEqual(target.read_bytes(), self.data[0])
        target.write_bytes(b"X" * len(self.data[0]))
        with self.assertRaisesRegex(m["DownloadError"], "missing or changed"):
            self.run_download()
        self.assertEqual(len(self.calls), 2)

    def test_catalog_refusal(self):
        def refuse(raw):
            self.catalog.write_bytes(raw)
            with self.assertRaises(m["DownloadError"]):
                m["read_catalog"](self.catalog, hashlib.sha256(raw).hexdigest())
        refuse(m["canonical"](self.tiles[1]) + m["canonical"](self.tiles[0]))
        refuse(m["canonical"](self.tiles[0]) * 2)
        refuse(m["canonical"](dict(self.tiles[0], lat=2)))
        refuse(m["canonical"](dict(self.tiles[0], etag='W/"weak"')))
        refuse(m["canonical"](dict(self.tiles[0], size=True)))
        refuse(self.raw.replace(b'"lat":0', b'"lat":0,"lat":0', 1))
        self.catalog.write_bytes(self.raw)
        with self.assertRaisesRegex(m["DownloadError"], "SHA-256"):
            m["read_catalog"](self.catalog, "0" * 64)

    def test_http_classification_and_retry(self):
        attempts = []
        def transient(req, timeout):
            attempts.append(req.full_url)
            if len(attempts) == 1:
                raise urllib.error.HTTPError(req.full_url, 503, "SlowDown", None, io.BytesIO())
            return self.open(req, timeout)
        with mock.patch.object(m["random"], "uniform", return_value=0), contextlib.redirect_stdout(io.StringIO()):
            manifest = m["run_download"](self.root, self.raw, self.tiles,
                sum(t["size"] for t in self.tiles), 1, 1, 1, 1, threading.Event(), transient)
        self.assertEqual(len(attempts), 3)
        self.assertEqual(len(manifest.splitlines()), 2)
        for status in (301, 404, 412):
            def permanent(req, timeout):
                raise urllib.error.HTTPError(req.full_url, status, "identity failure", None, io.BytesIO())
            with self.subTest(status=status), self.assertRaisesRegex(m["DownloadError"], f"HTTP {status}"):
                m["open_response"](permanent, self.tiles[0], 1)

    def test_identity_refusal(self):
        def bad(req, timeout):
            response = self.open(req, timeout)
            response.headers.replace_header("ETag", '"changed"')
            return response
        with self.assertRaisesRegex(m["DownloadError"], "ETag"):
            self.run_download(bad)
        self.assertFalse((self.root / "downloads.jsonl").exists())
        self.assertFalse((self.root / "tiles" / self.tiles[0]["key"]).exists())

    def test_short_body_refusal(self):
        def short(req, timeout):
            response = self.open(req, timeout)
            data = response.read()
            return Response(data[:-1], len(data), req.get_header("If-match").strip('"'))
        with self.assertRaisesRegex(m["DownloadError"], "exhausted transient retries"):
            self.run_download(short)
        self.assertFalse((self.root / "downloads.jsonl").exists())
        # An incomplete, uncheckpointed part is restarted as a full object.
        complete = self.run_download()
        self.assertEqual(len(complete.splitlines()), 2)

    def test_unverified_file_refusal(self):
        target = self.root / "tiles" / self.tiles[0]["key"]
        target.parent.mkdir(parents=True)
        target.write_bytes(self.data[0])
        with self.assertRaisesRegex(m["DownloadError"], "no checkpoint"):
            self.run_download()
        self.assertEqual(target.read_bytes(), self.data[0])


if __name__ == "__main__":
    unittest.main()
