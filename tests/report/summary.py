"""Generate the Markdown sections shared by the local and CI reports."""

import logging
import random
from html import escape

from export import export
from integrity import SAME_FILE, check
from report import DISK, FULL_HASHES, MODULE, group_label, integrity_totals, read_tests, statement_counts, test_counts


def details(summary, body):
    # Blank lines let GitHub parse the Markdown table inside the HTML block.
    return f"<details>\n<summary>{summary}</summary>\n\n{body}\n\n</details>"


def go_markdown(out, outcome, seconds=None):
    duration = f" · {seconds}s" if seconds is not None and seconds != "" else ""
    step = escape(f"Test step {outcome}{duration}")
    sections = ["## Go test report"]
    if not (out / "test-results.json").exists():
        sections.extend([step, "No test results. Check the build and server startup logs."])
        return "\n\n".join(sections) + "\n"

    results = read_tests(out)
    totals = results.totals
    covered, total = statement_counts(out)

    def rate(hits, count):
        return f"{100 * hits / count:.1f}%" if count else "—"

    names = sorted(results.packages.keys() | results.status.keys())
    summary = (
        f"<strong>{step}</strong><br>\n"
        f"Packages {len(names)} · Tests {sum(totals.values())} (including subtests) · "
        f"{totals['pass']} passed · {totals['fail']} failed · {totals['skip']} skipped · "
        f"Coverage {rate(sum(covered.values()), sum(total.values()))}"
    )
    rows = [
        "| Package | Status | Passed | Failed | Skipped | Coverage | Time |",
        "|---|---|---:|---:|---:|---:|---:|",
    ]
    for package in names:
        name = package.removeprefix(MODULE)
        counts = results.packages[package]
        result, elapsed = results.status.get(package, ("incomplete", 0))
        rows.append(
            f"| {name} | {result} | {counts['pass']} | {counts['fail']} | {counts['skip']} "
            f"| {rate(covered[name], total[name])} | {elapsed:.2f}s |"
        )
    sections.append(details(summary, "\n".join(rows)))

    failures = results.failures
    stderr = out / "test-stderr.log"
    if stderr.exists() and stderr.stat().st_size and outcome != "success":
        failures.insert(0, ("Go diagnostics", stderr.read_text(errors="replace")[-6000:]))
    if failures:
        sections.append("### Failure excerpts")
        for name, output in failures:
            sections.append(details(escape(name), f"<pre>{escape(output)}</pre>"))
        sections.append("Download **test-report** for full logs and available coverage files.")
    return "\n\n".join(sections) + "\n\n"


def storage_markdown(root):
    _, passed, _, _ = test_counts(root)
    covered, total = statement_counts(root)
    check(total[DISK], "missing disk bucket coverage")
    storage = [p for p in passed.keys() | total.keys() if p == "storage" or p.startswith("storage/")]
    lines = [
        "| 范围 | 通过用例（含子用例） | 覆盖语句 / 总数 | 语句覆盖率 |",
        "|---|---:|---:|---:|",
    ]
    for label, packages in [("storage/...", storage), (DISK, [DISK])]:
        count = sum(passed[p] for p in packages)
        hits = sum(covered[p] for p in packages)
        statements = sum(total[p] for p in packages)
        lines.append(f"| `{label}` | {count:,} | {hits:,} / {statements:,} | {hits / statements:.1%} |")
    return "\n".join(lines)


def digest_table(data, labels):
    rows = ["| 来源 | SHA-256 |", "|---|---|"]
    rows.extend(f"| {label} | `{data[key]}` |" for key, label in labels)
    return "\n".join(rows)


def examples_markdown(results):
    sparse = results.sparse["p512"]
    seeded, filled = sparse["seeded"], sparse["filled"]
    indexes = range(len(seeded) + len(filled))
    sparse_rows = [
        f"**缺片回填示例** · Pebble，分片大小 512 KiB，文件大小 {sparse['size']:,} 字节，尾片 {sparse['tail']:,} 字节。",
        "",
        f"先请求第 {'、'.join(map(str, seeded))} 片。随后完整 GET 只回源补齐第 {'、'.join(map(str, filled))} 片。"
        "再次读取和停源重启后均命中缓存。",
        "",
        "| 分片索引 | " + " | ".join(map(str, indexes)) + " |",
        "|---|" + "---:|" * len(indexes),
        "| 完整 GET | " + " | ".join("回填" if i in filled else "已缓存" for i in indexes) + " |",
    ]

    # Every chunk was verified against the fixture during export. Sample only for display.
    sample = results.scans["p512"]
    chunk = random.choice(sample["chunks"])
    chunk_hashes = (
        ("origin", "直连源站 206"),
        ("upstream", "实际回源"),
        ("disk", "磁盘分片"),
        ("response", "客户端 206"),
    )
    return "\n\n".join([
        "## 文件与分片测试",
        "首次完整响应、磁盘拼接、热命中和停源重启后的文件均与源文件一致。",
        details(
            f"<strong>缺片回填测试</strong> · {len(results.sparse)} 组通过 · 512 KiB 分片示例",
            "\n".join(sparse_rows),
        ),
        details(
            f"<strong>整文件 SHA-256</strong> · {sample['size']:,} 字节 · 全部一致",
            "Pebble 使用 512 KiB 分片。反序回填后，按索引从小到大拼接文件。\n\n"
            + digest_table(sample, FULL_HASHES),
        ),
        details(
            f"<strong>随机分片 SHA-256 验证</strong> · 索引 {chunk['index']} · {chunk['bytes']:,} 字节 · 四方一致",
            f"从同一文件的 {len(sample['chunks'])} 个已校验分片中随机抽取一片。"
            f"请求范围为 `bytes={chunk['start']}-{chunk['end']}`，对应 `range-sha256.csv` 中的 `p512` 组。\n\n"
            + digest_table(chunk, chunk_hashes),
        ),
    ])


def integrity_markdown(results):
    totals = integrity_totals(results)
    file_rows = [
        "| 分片大小 | 索引配置 | 文件用例 | 落盘分片 | 代理响应 | 响应区间 | 回源次数 |",
        "|---|---|---:|---:|---:|---:|---:|",
    ]
    scan_rows = [
        "| 分片大小 | 索引配置 | 回填顺序（索引） | 一致分片 / 回源次数 | 尾片字节 | 停源重启 |",
        "|---|---|---:|---:|---:|---|",
    ]
    for m in results.matrix:
        block, backend = group_label(m)
        file_rows.append(
            f"| {block} | {backend} | {m['files']} | {m['physical_chunks']:,} | "
            f"{m['proxy_responses']} | {m['response_parts']} | {m['upstream_calls']} |"
        )
        scan = results.scans[m["group"]]
        chunks = scan["chunks"]
        scan_rows.append(
            f"| {block} | {backend} | {chunks[-1]['index']:,} → 0 | {len(chunks):,} / {scan['requests']:,} "
            f"| {chunks[-1]['bytes']:,} | HIT |"
        )
    file_rows.append(
        "| **合计** | | {files} | {physical_chunks} | {proxy_responses} | {response_parts} | {upstream_calls} |"
        .format(**totals)
    )
    return "\n\n".join([
        "## 文件切片与逐片回填测试",
        "以下两轮使用独立的 Tavern 进程，结果不计入 Go 语句覆盖率。",
        details(
            "<strong>文件切片测试</strong> · {files} 个文件用例通过 · {physical_chunks} 个落盘分片".format(**totals),
            "\n".join(file_rows) + "\n\n"
            + "HTTP 200 共 {ok} 次，HTTP 206 共 {partial} 次，其中多段 Range 响应 {multipart} 次。".format(**totals),
        ),
        details(
            "<strong>逐片回填测试</strong> · {groups} 组通过 · {scan_count} 次 Range 请求".format(**totals),
            f"对同一份 {SAME_FILE:,} 字节的文件，从尾片反序回填至第 0 片。"
            "每片都核对直连源站、实际回源、磁盘和客户端的 SHA-256，结果全部一致。\n\n"
            + "\n".join(scan_rows),
        ),
    ])


def summarize(root, out, failures):
    sections = ["## 存储模块测试"]
    results = None
    try:
        sections.append(storage_markdown(root))
        if not failures:
            results = export(out)
            sections.extend([integrity_markdown(results), examples_markdown(results)])
    except Exception as exc:
        logging.exception("Report validation failed")
        failures.append(f"结果复核失败  {exc}")
    if failures:
        sections.append("### 验证未通过")
        sections.extend(f"<pre>{escape(reason[:500])}</pre>" for reason in failures)
    return "\n\n".join(sections) + "\n", results
