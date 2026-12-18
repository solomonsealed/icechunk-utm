#!/usr/bin/env python3
"""Download a locked public GLO-30 catalog into a resumable local directory."""
import argparse
import concurrent.futures
import datetime
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import random
import runpy
import signal
import ssl
import stat
import threading
import time
import urllib.error
import urllib.request


catalog_module = runpy.run_path(str(Path(__file__).with_name("glo30-catalog.py")))
ENDPOINT, TILE = catalog_module["ENDPOINT"], catalog_module["TILE"]
BLOCK = 1 << 20
MAX_CATALOG = 16 << 20
TRANSIENT_HTTP = {408, 429, 500, 502, 503, 504}
EMIT_LOCK = threading.Lock()


class DownloadError(Exception):
    """Permanent identity, input or local storage failure."""


class Retryable(Exception):
    """A transient response or transport failure."""


class Stopped(Exception):
    pass


def canonical(record):
    return (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode()


def json_object(pairs):
    record = {}
    for key, value in pairs:
        if key in record:
            raise DownloadError(f"duplicate JSON field {key}")
        record[key] = value
    return record


def decode(line):
    return json.loads(line, object_pairs_hook=json_object)


def strong_tag(tag):
    if not isinstance(tag, str):
        raise DownloadError("invalid ETag")
    if tag.startswith('"') and tag.endswith('"') and len(tag) >= 2:
        tag = tag[1:-1]
    if not tag or tag == "*" or any(ord(c) <= 32 or ord(c) >= 127 or c == '"' for c in tag):
        raise DownloadError("expected a strong opaque ETag")
    return '"' + tag + '"'


def valid_digest(value):
    return (isinstance(value, str) and len(value) == 64 and
            all(c in "0123456789abcdef" for c in value))


def read_limited(path, limit):
    with path.open("rb") as f:
        if not stat.S_ISREG(os.fstat(f.fileno()).st_mode):
            raise DownloadError(f"expected a regular file: {path}")
        data = f.read(limit + 1)
    if len(data) > limit:
        raise DownloadError(f"file exceeds {limit} bytes: {path}")
    return data


def read_catalog(path, expected):
    if not valid_digest(expected):
        raise DownloadError("catalog SHA-256 must be lowercase hex")
    raw = read_limited(path, MAX_CATALOG)
    actual = hashlib.sha256(raw).hexdigest()
    if actual != expected:
        raise DownloadError(f"catalog SHA-256 {actual}, want {expected}")
    tiles, previous = [], ""
    total = 0
    for number, line in enumerate(raw.splitlines(), 1):
        try:
            t = decode(line)
            if not isinstance(t, dict) or set(t) != {"key", "size", "etag", "modified", "lat", "lon"}:
                raise DownloadError("unexpected catalog fields")
            key, size = t["key"], t["size"]
            match = TILE.fullmatch(key) if isinstance(key, str) else None
            if match is None or key <= previous or type(size) is not int or not 0 < size < 1 << 63:
                raise DownloadError("invalid, duplicate or unsorted tile key/size")
            stem, ns, la, ew, lo = match.groups()
            lat, lon = int(la), int(lo)
            if ns == "S":
                if lat == 0:
                    raise DownloadError("noncanonical latitude")
                lat = -lat
            if ew == "W":
                if lon == 0:
                    raise DownloadError("noncanonical longitude")
                lon = -lon
            if not -90 <= lat < 90 or not -180 <= lon < 180 or type(t["lat"]) is not int or type(t["lon"]) is not int or (lat, lon) != (t["lat"], t["lon"]):
                raise DownloadError("tile coordinates disagree with key")
            strong_tag(t["etag"])
            stamp = datetime.datetime.fromisoformat(t["modified"].replace("Z", "+00:00"))
            if stamp.tzinfo is None:
                raise DownloadError("missing modification timezone")
            total += size
            if total >= 1 << 63:
                raise DownloadError("catalog byte count overflow")
            tiles.append(t)
            previous = key
        except (ValueError, TypeError, AttributeError, DownloadError) as exc:
            raise DownloadError(f"catalog line {number}: {exc}") from exc
    if not tiles:
        raise DownloadError("empty catalog")
    return raw, tiles, total


def sync_dir(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def check_link(path):
    if path.is_symlink():
        raise DownloadError(f"refusing symbolic link: {path}")


def directory(path):
    check_link(path)
    existed = path.exists()
    path.mkdir(exist_ok=True)
    if not existed:
        sync_dir(path.parent)
    if not path.is_dir():
        raise DownloadError(f"expected a directory: {path}")
    return path


def atomic_bytes(path, data):
    tmp = path.with_name(path.name + ".part")
    check_link(path)
    check_link(tmp)
    if path.exists():
        if read_limited(path, len(data)) != data:
            raise DownloadError(f"existing file differs: {path}")
        return
    with tmp.open("wb") as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
    if path.exists():
        raise DownloadError(f"file appeared during commit: {path}")
    os.replace(tmp, path)
    sync_dir(path.parent)


def hash_file(path, expected_size):
    check_link(path)
    h, size = hashlib.sha256(), 0
    with path.open("rb") as f:
        st = os.fstat(f.fileno())
        if not stat.S_ISREG(st.st_mode) or st.st_size != expected_size:
            raise DownloadError(f"file size/type differs: {path}")
        for block in iter(lambda: f.read(BLOCK), b""):
            size += len(block)
            if size > expected_size:
                raise DownloadError(f"file grew during validation: {path}")
            h.update(block)
    if size != expected_size:
        raise DownloadError(f"file size changed during validation: {path}")
    return h.hexdigest()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def public_opener():
    # The source is fixed, anonymous HTTPS. Never follow a redirect or use
    # proxy credentials or an ambient AWS credential provider.
    return urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect()).open


def one_header(response, name):
    values = response.headers.get_all(name, [])
    if len(values) != 1:
        raise DownloadError(f"expected one {name} response header")
    return values[0]


def open_response(open_url, tile, timeout):
    request = urllib.request.Request(ENDPOINT + tile["key"], headers={
        "If-Match": strong_tag(tile["etag"]), "Accept-Encoding": "identity",
        "User-Agent": "icechunk-utm-glo30-download/1",
    }, method="GET")
    try:
        return open_url(request, timeout=timeout)
    except urllib.error.HTTPError as exc:
        code = exc.code
        exc.close()
        if code in TRANSIENT_HTTP:
            raise Retryable(f"HTTP {code}") from exc
        raise DownloadError(f"locked object returned HTTP {code}") from exc
    except urllib.error.URLError as exc:
        if isinstance(exc.reason, ssl.SSLCertVerificationError):
            raise DownloadError("TLS certificate verification failed") from exc
        raise Retryable(str(exc)) from exc
    except (TimeoutError, ConnectionError, http.client.HTTPException) as exc:
        raise Retryable(str(exc)) from exc


def stream_tile(open_url, tile, part, timeout, stop, progress):
    h, left = hashlib.sha256(), tile["size"]
    response = open_response(open_url, tile, timeout)
    with response:
        if response.status != 200 or one_header(response, "ETag") != strong_tag(tile["etag"]):
            raise DownloadError("object response does not match locked ETag/status")
        length = one_header(response, "Content-Length")
        if not length.isdecimal() or int(length) != tile["size"]:
            raise DownloadError("object response does not match locked size")
        encoding = response.headers.get_all("Content-Encoding", [])
        if encoding not in ([], ["identity"]) or response.headers.get_all("Content-Range", []):
            raise DownloadError("unexpected encoded or partial object response")
        check_link(part)
        with part.open("wb") as f:
            while left:
                if stop.is_set():
                    raise Stopped()
                try:
                    block = response.read(min(BLOCK, left))
                except http.client.IncompleteRead as exc:
                    progress.network(len(exc.partial))
                    raise Retryable("short object response") from exc
                except (TimeoutError, ConnectionError, OSError, http.client.HTTPException) as exc:
                    raise Retryable(str(exc)) from exc
                if not block:
                    raise Retryable("short object response")
                progress.network(len(block))
                if len(block) > left:
                    raise DownloadError("object body exceeds locked size")
                f.write(block)
                h.update(block)
                left -= len(block)
            f.flush()
            os.fsync(f.fileno())
    return h.hexdigest()


class Progress:
    def __init__(self, total, count):
        self.total, self.count = total, count
        self.started = time.monotonic()
        self.lock = threading.Lock()
        self.bytes, self.done, self.reused, self.received, self.retries = 0, 0, 0, 0, 0

    def network(self, n):
        with self.lock:
            self.received += n

    def retry(self):
        with self.lock:
            self.retries += 1

    def completed(self, size, reused):
        with self.lock:
            self.done += 1
            self.bytes += size
            self.reused += int(reused)

    def report(self):
        with self.lock:
            elapsed = max(time.monotonic() - self.started, 1e-6)
            rate = self.bytes / elapsed
            return dict(tiles=self.done, total_tiles=self.count, reused_tiles=self.reused,
                        verified_bytes=self.bytes, total_bytes=self.total,
                        received_bytes=self.received, retries=self.retries,
                        elapsed_seconds=round(elapsed, 1),
                        verified_mb_per_second=round(rate / 1e6, 2),
                        received_mb_per_second=round(self.received / elapsed / 1e6, 2),
                        eta_seconds=round((self.total - self.bytes) / rate) if rate else None)


def emit(event, **fields):
    with EMIT_LOCK:
        print(json.dumps(dict(event=event, **fields), sort_keys=True), flush=True)


def verify_record(path, tile):
    check_link(path)
    record = decode(read_limited(path, 4096))
    want = {k: tile[k] for k in ("key", "size", "etag")}
    if not isinstance(record, dict) or set(record) != {*want, "sha256"} or type(record["size"]) is not int or any(record[k] != v for k, v in want.items()) or not valid_digest(record["sha256"]):
        raise DownloadError(f"checkpoint does not match catalog: {path}")
    return record


def publish(part, final):
    check_link(final)
    if final.exists():
        raise DownloadError(f"unverified destination already exists: {final}")
    os.replace(part, final)
    sync_dir(final.parent)


def download_one(tile, root, open_url, retries, timeout, stop, progress):
    if stop.is_set():
        raise Stopped()
    stem, name = tile["key"].split("/")
    target_dir = directory(root / "tiles" / stem)
    final = target_dir / name
    part = final.with_name(name + ".part")
    checkpoint = root / "checkpoints" / (stem + ".json")
    for path in (final, part, checkpoint):
        check_link(path)
    if checkpoint.exists():
        record = verify_record(checkpoint, tile)
        verified = final if final.exists() else part
        if not verified.exists() or hash_file(verified, tile["size"]) != record["sha256"]:
            raise DownloadError(f"completed tile missing or changed: {tile['key']}")
        if verified == part:
            publish(part, final)
        progress.completed(tile["size"], True)
        return record
    if final.exists():
        raise DownloadError(f"completed file has no checkpoint: {tile['key']}")
    for attempt in range(retries + 1):
        if stop.is_set():
            raise Stopped()
        try:
            sha = stream_tile(open_url, tile, part, timeout, stop, progress)
            break
        except Retryable as exc:
            if attempt == retries:
                raise DownloadError(f"{tile['key']}: exhausted transient retries: {exc}") from exc
            progress.retry()
            delay = min(30, 2 ** min(attempt, 5)) * random.uniform(0.8, 1.2)
            emit("retry", key=tile["key"], attempt=attempt + 1, reason=str(exc), wait_seconds=round(delay, 2))
            if stop.wait(delay):
                raise Stopped() from exc
    record = dict(key=tile["key"], size=tile["size"], etag=tile["etag"], sha256=sha)
    # The verified .part is durable before its sidecar. If interrupted
    # between the two renames, resume checks the sidecar and .part SHA and
    # finishes the publication without downloading the object again.
    sync_dir(target_dir)
    atomic_bytes(checkpoint, canonical(record))
    publish(part, final)
    progress.completed(tile["size"], False)
    return record


def run_download(root, raw, tiles, total, workers, retries, timeout, interval, stop, open_url):
    directory(root / "tiles")
    directory(root / "checkpoints")
    atomic_bytes(root / "catalog.jsonl", raw)
    progress = Progress(total, len(tiles))
    records = {}
    todo = iter(tiles)
    pending = {}
    next_report = time.monotonic() + interval
    executor = concurrent.futures.ThreadPoolExecutor(max_workers=workers)
    try:
        def schedule():
            if not stop.is_set():
                tile = next(todo, None)
                if tile is not None:
                    f = executor.submit(download_one, tile, root, open_url, retries, timeout, stop, progress)
                    pending[f] = tile["key"]
        for _ in range(workers):
            schedule()
        while pending:
            done, _ = concurrent.futures.wait(pending, timeout=1, return_when=concurrent.futures.FIRST_COMPLETED)
            for f in done:
                key = pending.pop(f)
                try:
                    records[key] = f.result()
                except Stopped:
                    raise
                except Exception as exc:
                    raise DownloadError(f"{key}: {exc}") from exc
            for _ in done:
                schedule()
            if time.monotonic() >= next_report:
                emit("progress", **progress.report())
                next_report = time.monotonic() + interval
            if stop.is_set():
                raise Stopped()
    finally:
        stop.set()
        executor.shutdown(wait=True, cancel_futures=True)
        emit("progress", **progress.report())
    if len(records) != len(tiles) or progress.bytes != total:
        raise Stopped()
    data = b"".join(canonical(records[t["key"]]) for t in tiles)
    manifest = root / "downloads.jsonl"
    atomic_bytes(manifest, data)
    emit("complete", downloads=str(manifest), sha256=hashlib.sha256(data).hexdigest(), **progress.report())
    return data


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--catalog", required=True, type=Path, help="original locked catalog JSONL")
    p.add_argument("--sha256", required=True, help="SHA-256 of its exact bytes")
    p.add_argument("--output", required=True, type=Path, help="dedicated local download directory")
    p.add_argument("--concurrency", type=int, default=8)
    p.add_argument("--retries", type=int, default=3, help="transient retries after the first attempt per object")
    p.add_argument("--timeout", type=float, default=60, help="socket timeout in seconds")
    p.add_argument("--progress-interval", type=float, default=30)
    args = p.parse_args()
    if not 1 <= args.concurrency <= 64 or not 0 <= args.retries <= 10 or not 0 < args.timeout <= 600 or not 0 < args.progress_interval <= 3600:
        p.error("invalid concurrency, retry, timeout or progress limit")
    stop = threading.Event()
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, lambda *_: stop.set())
    try:
        raw, tiles, total = read_catalog(args.catalog, args.sha256)
        root = args.output
        check_link(root)
        root.mkdir(parents=True, exist_ok=True)
        root = root.resolve()
        lock = root / ".glo30-download.lock"
        check_link(lock)
        with lock.open("a+b") as f:
            try:
                fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError as exc:
                raise DownloadError("another downloader holds this output directory") from exc
            emit("start", catalog_sha256=args.sha256, tiles=len(tiles), source_bytes=total,
                 output=str(root), concurrency=args.concurrency, retries=args.retries)
            run_download(root, raw, tiles, total, args.concurrency, args.retries, args.timeout,
                         args.progress_interval, stop, public_opener())
    except Stopped:
        emit("stopped", message="resume the same catalog and output directory")
        return 130
    except (DownloadError, OSError, ValueError) as exc:
        emit("error", reason=str(exc))
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
