"""Recompute the digests from the deterministic files before exporting the CSVs."""

import csv
import json
import math
from dataclasses import dataclass

from integrity import GROUPS, SAME_FILE, cases, check, fixture, sha


@dataclass
class Results:
    matrix: list
    steps: list
    scans: dict
    sparse: dict


def verify(ref, row, *fields):
    expected = sha(ref)
    for field in fields:
        check(row[field] == expected, f"{field} SHA-256 mismatch, expected {expected}, got {row[field]}")


def verify_chunks(ref, chunks, block, *fields):
    check(len(chunks) == math.ceil(len(ref) / block), "wrong slice count")
    for i, chunk in enumerate(chunks):
        start = i * block
        buf = ref[start : start + block]
        check(
            chunk["index"] == i
            and chunk["start"] == start
            and chunk["bytes"] == len(buf)
            and chunk["end"] == start + len(buf) - 1,
            f"wrong slice extent at index {i}",
        )
        verify(buf, chunk, "origin", "disk", *fields)


def sparse_example(obj):
    steps = obj["steps"]
    seeded = [
        int(s["phase"].removeprefix("seed-"))
        for s in steps
        if s["phase"].startswith("seed-") and s["phase"] != "seed-hit"
    ]
    missing = [c for c in obj["chunks"] if c["index"] not in seeded]
    # Only the initial Range requests and the first full GET contact the origin.
    count = next(s["upstream"] for s in steps if s["phase"] == "complete")
    fetched = sorted((r["start"], r["end"]) for r in obj["upstream"][-count:])
    expected = [(c["start"], c["end"]) for c in missing]
    check(count == len(missing) and fetched == expected, "sparse GET did not fetch exactly the missing chunks")
    return {
        "size": obj["size"],
        "tail": obj["chunks"][-1]["bytes"],
        "seeded": seeded,
        "filled": [c["index"] for c in missing],
    }


def write_csv(out, name, rows):
    with (out / (name + ".csv")).open("w", newline="", encoding="utf-8-sig") as stream:
        writer = csv.DictWriter(stream, fieldnames=rows[0])
        writer.writeheader()
        writer.writerows(rows)


def export(out):
    files, chunks, parts, upstream, ranges = [], [], [], [], []
    matrix, steps, scans, sparse = [], [], {}, {}
    for group, (db, kib, asynchronous) in GROUPS.items():
        block = kib * 1024
        meta = {"group": group, "indexdb": db, "slice_size_bytes": block, "async_flush_chunk": asynchronous}
        live = json.loads((out / "hash" / f"{group}.json").read_text())
        scan = json.loads((out / "scan" / f"{group}.json").read_text())
        for data in (live, scan):
            check(
                (data["group"], data["db"], data["block"], data["asyncFlush"])
                == (group, db, block, asynchronous)
                and "error" not in data,
                f"{group} invalid result",
            )
        objects = live["objects"]
        check([(o["case"], o["size"]) for o in objects] == cases(block, group), f"{group} incomplete cases")
        counts = {
            "files": len(objects),
            "physical_chunks": 0,
            "proxy_responses": 0,
            "response_parts": 0,
            "upstream_calls": 0,
        }
        for obj in objects:
            name, size = obj["case"], obj["size"]
            check(obj["passed"] and obj["upstream"] and obj["steps"], f"{group}/{name} incomplete")
            ref = fixture(name, size)
            verify(ref, obj, "fixture", "origin", "disk", "first", "hit", "restart")
            verify_chunks(ref, obj["chunks"], block)
            if name == "sparse":
                sparse[group] = sparse_example(obj)
            common = {**meta, "case": name, "file_size": size}
            files.append(
                dict(
                    **common,
                    chunk_count=len(obj["chunks"]),
                    file_sha256=obj["fixture"],
                    origin_http_sha256=obj["origin"],
                    disk_assembled_sha256=obj["disk"],
                    first_full_sha256=obj["first"],
                    cache_hit_sha256=obj["hit"],
                    offline_restart_sha256=obj["restart"],
                    upstream_calls=len(obj["upstream"]),
                    result="PASS",
                )
            )
            chunks.extend({**common, **c, "result": "PASS"} for c in obj["chunks"])
            counts["physical_chunks"] += len(obj["chunks"])
            counts["proxy_responses"] += len(obj["steps"])
            counts["upstream_calls"] += len(obj["upstream"])
            steps.extend(obj["steps"])
            for j, step in enumerate(obj["steps"], 1):
                check(
                    step["parts"] and step["code"] == (206 if step["range"] else 200), f"{name} HTTP response"
                )
                counts["response_parts"] += len(step["parts"])
                for k, part in enumerate(step["parts"], 1):
                    buf = ref[part["start"] : part["end"] + 1]
                    check(len(buf) == part["bytes"], f"{name} response length")
                    verify(buf, part, "origin", "disk", "response")
                    if len(step["parts"]) == 1:
                        verify(buf, step, "wireHash")
                    parts.append(
                        dict(
                            **common,
                            request_number=j,
                            phase=step["phase"],
                            raw_range=step["range"],
                            status=step["code"],
                            cache=step["cache"],
                            http_payload_size=step["wireBytes"],
                            http_payload_sha256=step["wireHash"],
                            part_number=k,
                            **part,
                            result="PASS",
                        )
                    )
            for call in obj["upstream"]:
                buf = ref[call["start"] : call["end"] + 1]
                check(len(buf) == call["size"], f"{name} upstream length")
                verify(buf, call, "sha256")
                upstream.append({**common, **call, "result": "PASS"})
        matrix.append({**meta, **counts})

        check(
            scan["passed"] and scan["size"] == SAME_FILE and scan["requests"] == len(scan["chunks"]),
            f"{group} incomplete scan",
        )
        ref = fixture("same-file", SAME_FILE)
        verify(ref, scan, "fixture", "origin", "disk", "response", "offline")
        verify_chunks(ref, scan["chunks"], block, "upstream", "response")
        for i, chunk in enumerate(scan["chunks"]):
            ranges.append(dict(**meta, request_number=scan["requests"] - i, **chunk, result="PASS"))
        scans[group] = scan

    write_csv(out, "matrix", matrix)
    write_csv(out, "full-file-sha256", files)
    write_csv(out, "disk-chunk-sha256", chunks)
    write_csv(out, "response-parts-sha256", parts)
    write_csv(out, "upstream-sha256", upstream)
    write_csv(out, "range-sha256", ranges)
    write_csv(
        out, "range-assembly-sha256", [{k: v for k, v in s.items() if k != "chunks"} for s in scans.values()]
    )
    return Results(matrix, steps, scans, sparse)
