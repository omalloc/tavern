"""Summarize test results and render the printable HTML report."""

import json
from collections import Counter, defaultdict, deque
from dataclasses import dataclass
from html import escape
from pathlib import Path
from string import Template

from integrity import check

MODULE = "github.com/omalloc/tavern/"
DISK = "storage/bucket/disk"
FULL_HASHES = (
    ("origin", "源站 GET"),
    ("disk", "落盘拼接"),
    ("response", "客户端拼接"),
    ("offline", "离线重启 HIT"),
)
PACKAGES = [
    DISK,
    "server/middleware/multirange",
    "storage/indexdb/nutsdb",
    "server/middleware/caching",
    "storage",
    "storage/bucket/memory",
    "storage/sharedkv",
]


def row(*cells):
    return "<tr>" + "".join(f"<td>{value}</td>" for value in cells) + "</tr>"


@dataclass
class GoTests:
    packages: dict
    status: dict
    failures: list
    top: int

    @property
    def totals(self):
        return sum(self.packages.values(), Counter())


def read_tests(out):
    """Collect package status, test counts and bounded diagnostic excerpts."""
    packages = defaultdict(Counter)
    status = {}
    logs = defaultdict(lambda: deque(maxlen=40))
    failures = []
    top = 0
    with (out / "test-results.json").open() as lines:
        for line in lines:
            event = json.loads(line)
            action = event["Action"]
            package = event.get("Package") or event.get("ImportPath", "go")
            test = event.get("Test", "")
            key = (package, test)
            if action in ("output", "build-output"):
                logs[key].append(event["Output"][-2000:])
            elif action in ("pass", "skip", "fail", "build-fail"):
                if test:
                    packages[package][action] += 1
                    top += "/" not in test
                elif action != "build-fail":
                    status[package] = (action, event.get("Elapsed", 0))
                # A package failure usually repeats its test or compiler diagnostics.
                detail = test or action == "build-fail" or not (
                    event.get("FailedBuild") or packages[package]["fail"]
                )
                if action in ("fail", "build-fail") and detail and len(failures) < 20:
                    failures.append((f"{package} {test}".strip(), "".join(logs[key])[-6000:]))
                logs.pop(key, None)

    return GoTests(packages, status, failures, top)


def test_counts(out):
    results = read_tests(out)
    packages = Counter(action for action, _ in results.status.values())
    tests = results.totals
    check(not results.failures and not packages["fail"], "failed Go test in success report")
    check(tests["pass"] and packages["pass"], "no successful Go tests")
    passed = Counter({pkg.removeprefix(MODULE): counts["pass"] for pkg, counts in results.packages.items()})
    return packages, passed, tests, results.top


def statement_counts(out):
    covered, total = Counter(), Counter()
    profile = out / "coverage.txt"
    if profile.exists():
        with profile.open() as lines:
            next(lines, None)  # mode
            for line in lines:
                location, n, hits = line.rsplit(maxsplit=2)
                pkg = location.rpartition("/")[0].removeprefix(MODULE)
                total[pkg] += int(n)
                if int(hits):
                    covered[pkg] += int(n)
    return covered, total


def go_summary(out):
    packages, passed, tests, top = test_counts(out)
    covered, total = statement_counts(out)
    check(total[DISK], "missing disk bucket coverage")
    package_rows = []
    for pkg in PACKAGES:
        rate = 100 * covered[pkg] / total[pkg] if total[pkg] else 0
        bar = f'<div class="percent"><span><i style="width:{rate:.2f}%"></i></span><b>{rate:.1f}%</b></div>'
        package_rows.append(
            row(
                f"<code>{pkg}</code>",
                passed[pkg],
                f"{covered[pkg]:,} / {total[pkg]:,}",
                bar if total[pkg] else "—",
            )
        )

    functions = {}
    with (out / "functions.txt").open() as lines:
        for line in lines:
            path, name, value = line.split()
            if path == "total:":
                functions["total"] = value
            elif path.startswith(MODULE + DISK + "/"):
                functions[path.rsplit("/", 1)[-1].split(":")[0], name] = value
    function_rows = []
    for left, right in [
        ("Store", "Remove"),
        ("loadLRU", "adjustDomain"),
        ("evictOne", "retryDomainCounts"),
        ("DiscardWithHash", "WriteChunkFile"),
    ]:
        cells = []
        for name in (left, right):
            source = "eviction.go" if name in ("adjustDomain", "retryDomainCounts", "evictOne") else "disk.go"
            cells.extend([f"<code>{name}</code>", functions.get((source, name), "—")])
        function_rows.append(row(*cells))

    hit, count = sum(covered.values()), sum(total.values())
    return {
        "packages": sum(packages.values()),
        "packages_passed": packages["pass"],
        "packages_skipped": packages["skip"],
        "passed": tests["pass"],
        "skipped": tests["skip"],
        "total_tests": sum(tests.values()),
        "top": top,
        "sub": sum(tests.values()) - top,
        "disk_passed": passed[DISK],
        "disk_total": total[DISK],
        "disk_covered": covered[DISK],
        "disk_rate": f"{covered[DISK] / total[DISK]:.1%}",
        "rate": f"{hit / count:.1%}",
        "covered": f"{hit:,}",
        "statements": f"{count:,}",
        "func_rate": functions["total"],
        "elapsed": (out / "elapsed.txt").read_text().strip(),
        "package_rows": "".join(package_rows),
        "function_rows": "".join(function_rows),
    }


def digests(data, labels):
    return "".join(f'<div class="dig"><b>{label}</b><code>{data[key]}</code></div>' for key, label in labels)


def group_label(m):
    size = m["slice_size_bytes"] // 1024
    block = "1 MiB" if size == 1024 else f"{size} KiB"
    backend = "NutsDB" if m["indexdb"] == "nutsdb" else "Pebble"
    if m["async_flush_chunk"]:
        backend += " · 异步"
    return block, backend


def integrity_totals(results):
    counts = {
        k: f"{sum(m[k] for m in results.matrix):,}"
        for k in ("files", "physical_chunks", "proxy_responses", "response_parts", "upstream_calls")
    }
    return dict(
        **counts,
        groups=len(results.scans),
        ok=sum(s["code"] == 200 for s in results.steps),
        partial=sum(s["code"] == 206 for s in results.steps),
        multipart=sum(len(s["parts"]) > 1 for s in results.steps),
        scan_count=f"{sum(s['requests'] for s in results.scans.values()):,}",
    )


def integrity_summary(results):
    matrix_rows, scan_rows = [], []
    for m in results.matrix:
        block, backend = group_label(m)
        matrix_rows.append(
            row(block, backend, m["files"], f"{m['physical_chunks']:,}", m["proxy_responses"], "通过")
        )
        chunks = results.scans[m["group"]]["chunks"]
        n = len(chunks)
        scan_rows.append(row(block, backend, f"{n:,}", f"{chunks[-1]['bytes']:,}", f"{n:,} / {n:,}", "HIT"))

    sparse = results.sparse["p512"]
    seeded, filled = sparse["seeded"], sparse["filled"]
    slices = "".join(
        f'<div class="slice {"fill" if i in filled else ""}"><b>#{i}</b>{"回填" if i in filled else "已缓存"}</div>'
        for i in range(len(seeded) + len(filled))
    )
    sample = results.scans["p512"]
    tail = sample["chunks"][-1]
    return dict(
        **integrity_totals(results),
        matrix_rows="".join(matrix_rows),
        scan_rows="".join(scan_rows),
        sparse_size=f"{sparse['size']:,}",
        sparse_tail=f"{sparse['tail']:,}",
        slices=slices,
        seeded="、".join(map(str, seeded)),
        filled="、".join(map(str, filled)),
        sample_size=f"{sample['size']:,}",
        full_hashes=digests(sample, FULL_HASHES),
        tail_hashes=digests(tail, [("origin", "源站 206"), ("disk", "磁盘分片"), ("response", "客户端 206")]),
        tail_index=tail["index"],
        tail_start=f"{tail['start']:,}",
        tail_end=f"{tail['end']:,}",
        tail_bytes=f"{tail['bytes']:,}",
    )


def render(out, info, failures, results):
    template = Path(__file__).with_name("report.html").read_text()
    stamp = escape(f"{info['date']}　·　{info['revision']}")
    platform = escape(
        f"omalloc/tavern　 ·　{info['branch']}　 ·　Go {info['go'].removeprefix('go')}　 ·　{info['platform']}"
    )
    if failures:
        reasons = failures.copy()
        with (out / "test-results.json").open() as events:
            for line in events:
                event = json.loads(line)
                if event["Action"] in ("fail", "build-fail"):
                    package = event.get("Package") or event.get("ImportPath", "go")
                    reasons.append(f"{package.removeprefix(MODULE)} {event.get('Test', '')}")
        details = "".join(f"<p>{escape(reason[:140])}</p>" for reason in reasons[:15])
        html = (
            template.split("<body>")[0]
            + f"""<body><section class="page">
        <div class="mast"><div><em>TV</em> TAVERN / 验证结果</div><div>{stamp}</div></div>
        <h1>验证未通过</h1><div class="intro">{platform}</div>
        <h2>失败项目</h2>{details}
        <aside>请查看本次运行目录内的 Go 测试摘要、对应分组的 JSON 和服务日志。</aside>
        </section></body></html>"""
        )
    else:
        html = Template(template).substitute(
            stamp=stamp, platform=platform, **go_summary(out), **integrity_summary(results)
        )
    (out / "report.html").write_text(html)
