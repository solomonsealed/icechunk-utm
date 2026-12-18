#!/usr/bin/env python3
"""Collect the unsigned public GLO-30 object metadata (no TIFF bodies)."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import tempfile
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET


ENDPOINT = "https://copernicus-dem-30m.s3.amazonaws.com/"
PREFIX = "Copernicus_DSM_COG_10_"
NS = "{http://s3.amazonaws.com/doc/2006-03-01/}"
TILE = re.compile(
    r"(Copernicus_DSM_COG_10_([NS])([0-9]{2})_00_([EW])([0-9]{3})_00_DEM)/\1\.tif"
)


def field(node, name):
    value = node.findtext(NS + name)
    if not value:
        raise ValueError(f"missing S3 listing field {name}")
    return value


def page_records(xml):
    root = ET.fromstring(xml)
    if root.tag != NS + "ListBucketResult":
        raise ValueError("not a ListObjectsV2 result")
    records = []
    objects = root.findall(NS + "Contents")
    for obj in objects:
        key = field(obj, "Key")
        match = TILE.fullmatch(key)
        if not match:
            continue
        _, ns, lat, ew, lon = match.groups()
        lat = int(lat) * (-1 if ns == "S" else 1)
        lon = int(lon) * (-1 if ew == "W" else 1)
        records.append(dict(key=key, size=int(field(obj, "Size")),
                            etag=field(obj, "ETag").strip('"'),
                            modified=field(obj, "LastModified"),
                            lat=lat, lon=lon))
    truncated = field(root, "IsTruncated")
    if truncated not in ("true", "false"):
        raise ValueError("invalid IsTruncated")
    next_token = field(root, "NextContinuationToken") if truncated == "true" else None
    return records, len(objects), next_token


def fetch_page(token):
    query = {"list-type": "2", "prefix": PREFIX, "max-keys": "1000"}
    if token is not None:
        query["continuation-token"] = token
    url = ENDPOINT + "?" + urllib.parse.urlencode(query)
    # The public listing requires no AWS account or credentials.
    with urllib.request.urlopen(url, timeout=60) as response:
        return response.read()


def collect(fetch=fetch_page):
    records = {}
    tokens = set()
    token = None
    pages = objects = 0
    while True:
        page, count, token = page_records(fetch(token))
        pages += 1
        objects += count
        for record in page:
            key = record["key"]
            if key in records:
                raise ValueError(f"duplicate tile {key}")
            records[key] = record
        if token is None:
            break
        if token in tokens:
            raise ValueError("repeated continuation token")
        tokens.add(token)
    if not records:
        raise ValueError("no DEM tiles in listing")
    rows = [records[k] for k in sorted(records)]
    data = "".join(json.dumps(row, sort_keys=True, separators=(",", ":")) + "\n"
                   for row in rows).encode("utf-8")
    return data, dict(pages=pages, object_entries=objects, tile_count=len(rows),
                      source_bytes=sum(row["size"] for row in rows),
                      inventory_bytes=len(data), sha256=hashlib.sha256(data).hexdigest())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="new catalog JSONL path")
    args = parser.parse_args()
    output = args.output
    if output.exists() or not output.parent.is_dir():
        parser.error("choose a new output file in an existing directory")
    data, summary = collect()
    # Publish a complete inventory without replacing an existing lock file.
    fd, tmp = tempfile.mkstemp(prefix=".glo30-catalog-", dir=output.parent)
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
        os.link(tmp, output)
    finally:
        os.unlink(tmp)
    print(json.dumps(summary, sort_keys=True))


if __name__ == "__main__":
    main()
