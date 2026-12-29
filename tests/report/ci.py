"""Run the disk checks against the CI build and summarize them for GitHub Actions."""

import logging
from html import escape
from pathlib import Path

from export import export
from integrity import SAME_FILE
from report import DISK, group_label, integrity_totals, statement_counts, test_counts
from run import run_integrity


def storage_markdown(root):
    _, passed, _, _ = test_counts(root)
    covered, total = statement_counts(root)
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


def integrity_markdown(out):
    matrix, steps, scans = export(out)
    file_rows, scan_rows = [], []
    for m in matrix:
        block, backend = group_label(m)
        file_rows.append(
            f"| {block} | {backend} | {m['files']} | {m['physical_chunks']:,} | "
            f"{m['proxy_responses']} | {m['response_parts']} | {m['upstream_calls']} |"
        )
        scan = scans[m["group"]]
        chunks = scan["chunks"]
        scan_rows.append(
            f"| {block} | {backend} | {chunks[-1]['index']:,} → 0 | {len(chunks):,} / {scan['requests']:,} "
            f"| {chunks[-1]['bytes']:,} | HIT |"
        )
    return """以下两轮使用独立的 Tavern 进程，结果不计入 Go 语句覆盖率。

### 文件与分片

**{files} 个文件用例通过**，校验了 **{physical_chunks} 个落盘分片**。首次完整响应、热命中和停源重启后的 SHA-256 均与源站一致。

| 分片大小 | 索引配置 | 文件用例 | 落盘分片 | 代理响应 | 响应区间 | 回源次数 |
|---|---|---:|---:|---:|---:|---:|
{file_rows}
| **合计** | | {files} | {physical_chunks} | {proxy_responses} | {response_parts} | {upstream_calls} |

HTTP 200 共 {ok} 次，HTTP 206 共 {partial} 次，其中多段 Range 响应 {multipart} 次。

### 反序逐片回填

**{groups} 组用例通过**。对同一份 {size:,} 字节的文件从尾片回填至第 0 片，共发起 **{scan_count} 次 Range 请求**。
每片都核对直连源站、实际回源、磁盘和客户端的 SHA-256，结果全部一致。

| 分片大小 | 索引配置 | 回填顺序（索引） | 一致分片 / 回源次数 | 尾片字节 | 停源重启 |
|---|---|---:|---:|---:|---|
{scan_rows}""".format(
        **integrity_totals(matrix, steps, scans),
        size=SAME_FILE,
        file_rows="\n".join(file_rows),
        scan_rows="\n".join(scan_rows),
    )


def main():
    out = Path("bin/storage-report")
    out.mkdir()
    failures = run_integrity(Path("bin/tavern").resolve(), out)
    sections = ["## 存储模块测试"]
    try:
        sections.append(storage_markdown(Path.cwd()))
        if not failures:
            sections.append(integrity_markdown(out))
    except Exception as exc:
        logging.exception("Report validation failed")
        failures.append(f"结果复核失败  {exc}")
    if failures:
        sections.append("### 验证未通过")
        sections.extend(f"<pre>{escape(reason[:500])}</pre>" for reason in failures)
    sections.append("分组记录与日志见 **test-report** 中的 `bin/storage-report/`。文件与分片见 `hash/`，反序逐片回填见 `scan/`。")
    (out / "summary.md").write_text("\n\n".join(sections) + "\n")
    if failures:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
