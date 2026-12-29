"""Local HTTP integrity check for a compiled Tavern binary (Python 3.9+, Unix)."""

import concurrent.futures
import contextlib
import hashlib
import http.client
import http.server
import json
import logging
import re
import socket
import subprocess
import tempfile
import threading
import time
import traceback
from pathlib import Path

HOST = "hash-check.test"
SAME_FILE = (4 << 20) + 12345
GROUPS = {
    "p4": ("pebble", 4, False),
    "p64": ("pebble", 64, False),
    "p256": ("pebble", 256, False),
    "p512": ("pebble", 512, False),
    "p1024": ("pebble", 1024, False),
    "p512async": ("pebble", 512, True),
    "n512": ("nutsdb", 512, False),
}


def sha(data):
    return hashlib.sha256(data).hexdigest()


def check(condition, message):
    if not condition:
        raise AssertionError(message)


class Origin(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def do_GET(self):
        file = self.server.files.get(self.path)
        if file is None:
            self.send_error(404)
            return
        filename, etag = file
        size = filename.stat().st_size
        raw = self.headers.get("Range", "")
        start, end = 0, size - 1
        if raw:
            m = re.fullmatch(r"bytes=(\d*)-(\d*)", raw)
            if not m or not (m[1] or m[2]):
                self.send_error(416)
                return
            if m[1]:
                start = int(m[1])
                if m[2]:
                    end = min(int(m[2]), end)
            else:
                start = max(0, size - int(m[2]))
        if start > end:
            self.send_error(416)
            return
        with filename.open("rb") as src:
            src.seek(start)
            data = src.read(end + 1 - start)
        record = {
            "path": self.path,
            "direct": self.headers.get("X-Reference") == "1",
            "range": raw,
            "start": start,
            "end": end,
            "size": len(data),
            "sha256": sha(data),
        }
        with self.server.lock:
            self.server.calls.append(record)
        self.send_response(206 if raw else 200)
        self.send_header("Cache-Control", "public, max-age=3600")
        self.send_header("ETag", '"' + etag + '"')
        self.send_header("Accept-Ranges", "bytes")
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(len(data)))
        if raw:
            self.send_header("Content-Range", f"bytes {start}-{end}/{size}")
        self.end_headers()
        self.wfile.write(data)


class LocalClient(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.host)


def get(address, path, raw="", timeout=90):
    headers = {
        "Host": "localhost" if path.startswith("/healthz/") else HOST,
        "Accept-Encoding": "identity",
        "Connection": "close",
    }
    if isinstance(address, int):
        conn = http.client.HTTPConnection("127.0.0.1", address, timeout=timeout)
        headers["X-Reference"] = "1"
    else:
        conn = LocalClient(str(address), timeout=timeout)
    if raw:
        headers["Range"] = raw
    try:
        conn.request("GET", path, headers=headers)
        resp = conn.getresponse()
        body = resp.read()
        return resp.status, resp.headers, body
    finally:
        conn.close()


def config(work, db, block, asynchronous, port, wait_ms):
    return f"""strict: true
pidfile: {work}/proxy.pid
logger:
  level: warn
server:
  addr: "{work}/proxy.sock"
  read_timeout: 90s
  write_timeout: 90s
  idle_timeout: 90s
  read_header_timeout: 5s
  pprof:
    username: local
    password: local-only
  access_log:
    enabled: false
  middleware:
    - name: recovery
      options:
        fail_count_threshold: 20
        fail_window: 60
    - name: multirange
      options:
        merge: false
    - name: caching
      options:
        fuzzy_refresh: false
        collapsed_request: true
        collapsed_request_wait_timeout: {wait_ms}ms
        include_query_in_cache_key: true
        async_flush_chunk: {str(asynchronous).lower()}
storage:
  driver: native
  db_type: {db}
  db_path: index
  selection_policy: hashring
  slice_size: {block}
  diraware:
    enabled: false
  migration:
    enabled: false
  buckets:
    - path: {work}/bucket
      type: warm
upstream:
  address:
    - http://127.0.0.1:{port}
  max_idle_conns: 128
  max_idle_conns_per_host: 32
  max_connections_per_server: 64
"""


@contextlib.contextmanager
def proxy(binary, work, logfile):
    addr = work / "proxy.sock"
    with logfile.open("ab") as log:
        p = subprocess.Popen(
            [str(binary), "-c", "config.yaml"], cwd=work, stdout=log, stderr=subprocess.STDOUT
        )
        try:
            for _ in range(200):
                if p.poll() is not None:
                    raise RuntimeError(f"startup failed, see {logfile}")
                try:
                    if get(addr, "/healthz/readiness-probe", timeout=2)[0] == 200:
                        break
                except OSError:
                    pass
                time.sleep(0.05)
            else:
                raise TimeoutError("proxy readiness")
            # The HTTP readiness route precedes the 300 ms AfterStart hook and signal setup.
            time.sleep(0.45)
            yield addr
        finally:
            if p.poll() is None:
                p.terminate()
                try:
                    p.wait(timeout=30)
                except subprocess.TimeoutExpired:
                    p.kill()
                    p.wait()
                    raise
        check(p.returncode == 0, f"Tavern exit {p.returncode}, see {logfile}")


def disk_parts(work, path):
    # Tavern's filename is SHA-1 of the URL. All content checks use SHA-256.
    key = hashlib.sha1(("http://" + HOST + path).encode()).hexdigest()
    return work / "bucket" / key[0] / key[2:4], key


def part(work, path, index):
    parent, key = disk_parts(work, path)
    return parent / f"{key}-{index:06d}"


def wait_for_parts(work, path, block, ref, indexes):
    deadline = time.monotonic() + 15
    for idx in indexes:
        name = part(work, path, idx)
        while not name.is_file():
            if time.monotonic() > deadline:
                raise AssertionError(f"{path} missing {name.name}")
            time.sleep(0.01)
        buf = name.read_bytes()
        check(buf == ref[idx * block : (idx + 1) * block], f"{path} chunk {idx} differs")


def assembled(work, path, block, ref, obj):
    count = (len(ref) + block - 1) // block
    wait_for_parts(work, path, block, ref, range(count))
    parent, key = disk_parts(work, path)
    names = sorted(p.name for p in parent.glob(key + "-*"))
    check(names == [f"{key}-{i:06d}" for i in range(count)], f"{path} unexpected chunk set")
    disk = bytearray()
    for i in range(count):
        name = part(work, path, i)
        buf = name.read_bytes()
        a, b = i * block, min((i + 1) * block, len(ref))
        obj["chunks"].append(
            {
                "index": i,
                "start": a,
                "end": b - 1,
                "bytes": len(buf),
                "origin": sha(ref[a:b]),
                "disk": sha(buf),
                "filename": name.name,
            }
        )
        disk.extend(buf)
    check(disk == ref, f"{path} assembly differs")
    return bytes(disk)


def parts_from_multipart(headers, data, spans, size):
    check(headers.get_content_type() == "multipart/byteranges", "multipart media type")
    marker = b"--" + headers.get_boundary().encode()
    pieces = data.split(marker)
    check(len(pieces) == len(spans) + 2 and pieces[-1].startswith(b"--"), "multipart count")
    result = []
    for (a, b), chunk in zip(spans, pieces[1:-1]):
        meta, sep, payload = chunk.partition(b"\r\n\r\n")
        check(sep and payload.endswith(b"\r\n"), "multipart separator")
        check(
            f"content-range: bytes {a}-{b}/{size}".encode() in meta.lower().split(b"\r\n"),
            f"multipart content range {a}-{b}",
        )
        result.append(payload[:-2])
    return result


def validate_step(addr, obj, ref, phase, spans=None, raw=None, hit=False, calls=None):
    size = len(ref)
    full = spans is None
    if full:
        spans = [(0, size - 1)]
    if raw is None:
        raw = "" if full else "bytes=" + ",".join(f"{a}-{b}" for a, b in spans)
    before = len(calls) if calls is not None else None
    code, h, data = get(addr, obj["path"], raw)
    cache = h.get("X-Cache", "-").split()[0]
    r = {
        "phase": phase,
        "range": raw,
        "code": code,
        "cache": cache,
        "wireBytes": len(data),
        "wireHash": sha(data),
        "upstream": len(calls) - before if calls is not None else None,
        "parts": [],
    }
    check(cache in ("HIT", "MISS", "PART_HIT", "PART_MISS"), f"{phase} X-Cache {cache}")
    check(code == (200 if full else 206), f"{phase} HTTP {code} {data[:80]!r}")
    check(h.get("Content-Length") == str(len(data)), f"{phase} content length {dict(h)}")
    if hit:
        check(cache == "HIT", f"{phase} expected HIT, got {cache}")
    if cache == "HIT":
        check(r["upstream"] in (0, None), f"{phase} HIT contacted origin")
    if len(spans) > 1:
        bodies = parts_from_multipart(h, data, spans, size)
    else:
        a, b = spans[0]
        if not full:
            check(h.get("Content-Range") == f"bytes {a}-{b}/{size}", f"{phase} {h.get('Content-Range')}")
        bodies = [data]
    for (a, b), body in zip(spans, bodies):
        expected = ref[a : b + 1]
        r["parts"].append(
            {"start": a, "end": b, "bytes": len(body), "origin": sha(expected), "response": sha(body)}
        )
        check(expected == body, f"{phase} response differs at {a}-{b}")
    return r


def verify_disk_ranges(work, block, obj, rows):
    for r in rows:
        for x in r["parts"]:
            a, b = x["start"], x["end"]
            # Read only the files that back this response, including partially filled objects.
            pieces = []
            for i in range(a // block, b // block + 1):
                buf = part(work, obj["path"], i).read_bytes()
                pieces.append(buf[max(0, a - i * block) : b + 1 - i * block])
            got = sha(b"".join(pieces))
            x["disk"] = got
            check(got == x["origin"] == x["response"], f"{r['phase']} disk digest mismatch")


def cases(block, name):
    if name == "p4":
        return [("limit4096", 4096 * block), ("limit4097", 4096 * block + 37)]
    return [
        ("tiny", 1),
        ("below", block - 1),
        ("exact", block),
        ("above", block + 1),
        ("double", 2 * block),
        ("same-file", SAME_FILE),
        ("cross", 3 * block + 37),
        ("sparse", 6 * block + 12345),
        ("parallel", 16 * block + 257),
    ] + ([("bitmap130", 129 * block + 257)] if name == "p64" else [])


def exercise(work, addr, obj, ref, origin, block):
    path = obj["path"]
    size = len(ref)
    count = (size + block - 1) // block
    calls = origin.calls
    steps = obj["steps"]
    kind = obj["case"]

    def step(phase, spans=None, raw=None, hit=False):
        r = validate_step(addr, obj, ref, phase, spans, raw, hit, calls)
        steps.append(r)
        return r

    def span(i):
        return [(block * i, min(size, block * (i + 1)) - 1)]

    def check_partial(rows):
        indexes = sorted(
            {i for r in rows for x in r["parts"] for i in range(x["start"] // block, x["end"] // block + 1)}
        )
        wait_for_parts(work, path, block, ref, indexes)
        verify_disk_ranges(work, block, obj, rows)

    if kind == "cross":
        check_partial([step("cross-miss", [(block - 31, block + 63)])])
    elif kind in ("sparse", "bitmap130", "limit4097"):
        order = {
            "sparse": [1, 3, 5],
            "bitmap130": [64, 63, 128, 127, 129],
            "limit4097": [4096, 63, 64, 127, 128],
        }[kind]
        for i in order:
            check_partial([step("seed-" + str(i), span(i))])
        check_partial([step("seed-hit", span(order[0]), hit=True)])
    elif kind == "parallel":
        check_partial([step("seed-0", span(0))])
        gate = threading.Barrier(16, timeout=15)

        def fill(i):
            gate.wait()
            return validate_step(addr, obj, ref, "thread-" + str(i), span(i))

        with concurrent.futures.ThreadPoolExecutor(max_workers=16) as pool:
            group = list(pool.map(fill, range(1, 17)))
        steps.extend(group)
        check_partial(group)
    first = step("full" if not steps else "complete", hit=kind == "parallel")
    if kind in ("cross", "sparse", "bitmap130", "limit4097"):
        check(first["upstream"] > 0, "gaps were not filled from origin")
    elif kind != "parallel":
        check(first["cache"] == "MISS" and first["upstream"] > 0, "cold request was not a MISS")
    if kind == "sparse":
        expected = [span(i)[0] for i in range(count) if i not in order]
        fetched = [(c["start"], c["end"]) for c in calls[-first["upstream"] :]]
        check(sorted(fetched) == expected, f"{path} expected only gaps {expected}, got {fetched}")
    disk = assembled(work, path, block, ref, obj)
    obj.update(disk=sha(disk), first=first["wireHash"])
    hot = step("hit", hit=True)
    obj["hit"] = hot["wireHash"]
    if count >= 3:
        step("boundary", [(block - 1, block)], hit=True)
        step("unaligned", [(block - 13, 2 * block + 7)], hit=True)
        step("suffix", [(size - 23, size - 1)], raw="bytes=-23", hit=True)
        step("open-end", [(size - 61, size - 1)], raw=f"bytes={size - 61}-", hit=True)
        step("clipped", [(size - 19, size - 1)], raw=f"bytes={size - 19}-{size + 48}", hit=True)
        step("multipart", [(0, 31), (block - 7, block + 19), (size - 18, size - 1)], hit=True)
        step("overlap", [(0, 63), (40, 101)], hit=True)
    verify_disk_ranges(work, block, obj, [r for r in steps if "disk" not in r["parts"][0]])


@contextlib.contextmanager
def serve(handler):
    with http.server.ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        server.socket.listen(64)
        thread = threading.Thread(target=server.serve_forever, args=(0.05,), daemon=True)
        thread.start()
        try:
            yield server
        finally:
            server.shutdown()
            thread.join()


def fixture(kind, n):
    return hashlib.shake_256(f"{kind}/{n}".encode()).digest(n)


def fetch_reference(server, work, path, kind, size, result):
    src = work / (kind + ".bin")
    src.write_bytes(fixture(kind, size))
    result["fixture"] = sha(src.read_bytes())
    server.files[path] = (src, result["fixture"])
    code, _, ref = get(server.server_port, path)
    result["origin"] = sha(ref)
    check(
        code == 200 and len(ref) == size and result["origin"] == result["fixture"],
        f"{path} direct origin mismatch",
    )
    return ref


def scan(server, work, addr, result):
    """Independently fetch every slice, tail first, before the offline restart."""
    path = "/verify/descending.bin"
    n, block = SAME_FILE, result["block"]
    count = (n + block - 1) // block
    result.update(size=n, chunks=[])
    original = fetch_reference(server, work, path, "same-file", n, result)
    client = bytearray(n)
    for i in reversed(range(count)):
        a = i * block
        b = min(n, a + block) - 1
        raw = f"bytes={a}-{b}"
        cr = f"bytes {a}-{b}/{n}"
        code, head, src = get(server.server_port, path, raw)
        check(
            code == 206 and head.get("Content-Range") == cr and src == original[a : b + 1],
            f"origin range {i}",
        )
        before = len(server.calls)
        code, h, body = get(addr, path, raw)
        check(
            code == 206
            and h.get("Content-Range") == cr
            and h.get("Content-Length") == str(len(body))
            and len(body) == b - a + 1,
            f"response range {i} HTTP {code} {dict(h)}",
        )
        wait_for_parts(work, path, block, original, [i])
        buf = part(work, path, i).read_bytes()
        emitted = server.calls[before:]
        check(
            len(emitted) == 1
            and not emitted[0]["direct"]
            and emitted[0]["start"] == a
            and emitted[0]["end"] == b,
            f"upstream range {i} {emitted}",
        )
        digests = {
            "origin": sha(src),
            "upstream": emitted[0]["sha256"],
            "disk": sha(buf),
            "response": sha(body),
        }
        check(len(set(digests.values())) == 1 and buf == body == src, f"chunk {i} {digests}")
        client[a : b + 1] = body
        result["chunks"].append(
            dict(index=i, start=a, end=b, bytes=b - a + 1, cache=h.get("X-Cache", "-").split()[0], **digests)
        )
    result["chunks"].reverse()
    result["requests"] = sum(not c["direct"] for c in server.calls)
    result["response"] = sha(client)
    result["disk"] = sha(b"".join(part(work, path, i).read_bytes() for i in range(count)))
    check(result["requests"] == count, "unexpected range fetch count")


def live_files(server, work, addr, result):
    block = result["block"]
    result["objects"] = []
    for kind, n in cases(block, result["group"]):
        path = f"/verify/{kind}.bin"
        obj = {"case": kind, "path": path, "size": n, "steps": [], "chunks": []}
        result["objects"].append(obj)
        try:
            ref = fetch_reference(server, work, path, kind, n, obj)
            exercise(work, addr, obj, ref, server, block)
            calls = [c for c in server.calls if c["path"] == path and not c["direct"]]
            obj["upstream"] = calls
            check(calls, f"{path} never fetched from origin")
            for c in calls:
                check(c["sha256"] == sha(ref[c["start"] : c["end"] + 1]), f"{path} upstream body mismatch")
        except Exception:
            logging.getLogger(__name__).exception("Live check failed for %s", path)
            obj["error"] = traceback.format_exc()


def offline_files(files, work, addr, result):
    block = result["block"]
    if "objects" not in result:
        code, h, body = get(addr, "/verify/descending.bin")
        check(
            code == 200
            and h.get("X-Cache", "-").split()[0] == "HIT"
            and body == files["/verify/descending.bin"][0].read_bytes(),
            "offline HIT",
        )
        result["offline"] = sha(body)
        check(
            len({result[k] for k in ("fixture", "origin", "disk", "response", "offline")}) == 1,
            "range assembly differs after restart",
        )
        return
    for obj in result["objects"]:
        if "error" in obj:
            continue
        try:
            ref = files[obj["path"]][0].read_bytes()
            r = validate_step(addr, obj, ref, "offline-restart", hit=True)
            verify_disk_ranges(work, block, obj, [r])
            obj["steps"].append(r)
            obj["restart"] = r["wireHash"]
            check(
                len({obj[k] for k in ("fixture", "origin", "disk", "first", "hit", "restart")}) == 1,
                "whole-object digest mismatch",
            )
            obj["passed"] = True
        except Exception:
            logging.getLogger(__name__).exception("Restart check failed for %s", obj["path"])
            obj["error"] = traceback.format_exc()
    errors = [x["case"] for x in result["objects"] if "error" in x]
    check(not errors, f"failed cases {errors}")


def run_group(binary, out, name, descending):
    db, kib, async_flush = GROUPS[name]
    block = kib * 1024
    result = {"group": name, "db": db, "block": block, "asyncFlush": async_flush}
    logfile = out / (name + ".log")
    with tempfile.TemporaryDirectory(prefix="tvhash-", dir="/tmp") as root:
        work = Path(root)
        try:
            with serve(Origin) as server:
                server.files, server.calls, server.lock = {}, [], threading.Lock()
                # Serial Range requests have no peers to wait for. Keep the full window for concurrency.
                cfg = config(work, db, block, async_flush, server.server_port, 1 if descending else 100)
                (work / "config.yaml").write_text(cfg)
                with proxy(binary, work, logfile) as addr:
                    if descending:
                        scan(server, work, addr, result)
                    else:
                        live_files(server, work, addr, result)
            # No origin is listening when the new process reopens the same bucket.
            with proxy(binary, work, logfile) as addr:
                offline_files(server.files, work, addr, result)
            result["passed"] = True
        except Exception:
            result["error"] = traceback.format_exc()
            raise
        finally:
            (out / (name + ".json")).write_text(json.dumps(result, indent=1))


def run_integrity(binary, out):
    failures = []
    for phase in ("hash", "scan"):
        (out / phase).mkdir()
        for name in GROUPS:
            print(f"{phase}/{name}", end=" ", flush=True)
            try:
                run_group(binary, out / phase, name, phase == "scan")
                print("OK")
            except Exception as exc:
                logging.getLogger(__name__).exception("FAIL %s/%s", phase, name)
                failures.append(f"{phase}/{name}.json  {exc}")
    return failures
