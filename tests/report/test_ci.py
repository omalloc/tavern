import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import ci
import summary as markdown
from export import Results, sparse_example
from report import DISK, MODULE


class WorkflowTest(unittest.TestCase):
    def test_ci_filters_expanded_go_packages_by_exact_name(self):
        excluded = "example/cmd/tq\nexample/tests/mockserver/sub\n"
        all_packages = excluded + "example/cmd/tqx\nexample/storage\n"
        with patch.object(ci.subprocess, "check_output", side_effect=[excluded, all_packages]) as go_list:
            self.assertEqual(ci.ci_packages(), ["example/cmd/tqx", "example/storage"])
        self.assertIn("./tests/mockserver/...", go_list.call_args_list[0].args[0])
        self.assertEqual(go_list.call_args_list[1].args[0], ["go", "list", "./..."])

    def test_failed_test_step_preserves_exit_code_and_duration(self):
        with tempfile.TemporaryDirectory() as tmp:
            output = Path(tmp) / "outputs"
            with patch.dict(os.environ, GITHUB_OUTPUT=str(output)), \
                    patch.object(ci, "ci_packages", return_value=["example/storage"]), \
                    patch.object(ci, "run_go_tests", return_value=(1, 12.7)) as run:
                self.assertEqual(ci.run_ci_tests(), 1)
            self.assertEqual(run.call_args.args[-1], ["example/storage"])
            self.assertEqual(output.read_text(), "duration=13\n")


class GoSummaryTest(unittest.TestCase):
    def render(self, events, outcome):
        script = Path(__file__).with_name("ci.py").resolve()
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            if events is not None:
                (root / "test-results.json").write_text("\n".join(map(json.dumps, events)))
                (root / "coverage.txt").write_text("mode: set\np/x.go:1.1,2.1 1 1\np/x.go:3.1,4.1 2 0\n")
            return subprocess.check_output(
                [sys.executable, "-B", script, "summary"], cwd=root, text=True,
                env={**os.environ, "TEST_OUTCOME": outcome, "TEST_SECONDS": "24"},
            )

    def test_package_table_collapsed_with_dynamic_summary(self):
        md = self.render([
            {"Action": "pass", "Package": "p", "Test": "TestA"},
            {"Action": "skip", "Package": "p", "Test": "TestA/sub"},
            {"Action": "pass", "Package": "p"},
        ], "success")
        self.assertIn("<details>\n<summary><strong>Test step success · 24s</strong><br>\n"
                      "Packages 1 · Tests 2 (including subtests) · 1 passed · 0 failed · 1 skipped · "
                      "Coverage 33.3%</summary>\n\n| Package |", md)
        self.assertIn("| p | pass | 1 | 0 | 1 | 33.3% | 0.00s |\n\n</details>", md)

    def test_failures_stay_outside_the_package_table(self):
        event = {"Package": "p", "Test": "TestFail"}
        md = self.render([
            dict(event, Action="output", Output="bad <response>"),
            dict(event, Action="fail"),
            {"Package": "p", "Action": "fail"},
        ], "failure")
        self.assertIn("1 failed", md)
        self.assertLess(md.index("</details>"), md.index("### Failure excerpts"))
        self.assertIn("bad &lt;response&gt;", md)
        missing = self.render(None, "skipped")
        self.assertIn("No test results", missing)
        self.assertNotIn("<details>", missing)

    def test_build_failure_without_coverage_keeps_diagnostics(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp)
            event = {"ImportPath": MODULE + "storage"}
            events = [
                dict(event, Action="build-output", Output="compiler <error>"),
                dict(event, Action="build-fail"),
            ]
            (out / "test-results.json").write_text("\n".join(map(json.dumps, events)))
            (out / "test-stderr.log").write_text("failed to build")
            md = markdown.go_markdown(out, "failure", 0)
        self.assertIn("Test step failure · 0s", md)
        self.assertIn("Coverage —", md)
        self.assertIn("compiler &lt;error&gt;", md)
        self.assertIn("failed to build", md)


class SummaryTest(unittest.TestCase):
    def test_storage_coverage_weights_statements_and_excludes_other_packages(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            events = []
            profile = ["mode: set"]
            for pkg, count, hits in [("storage", 1, 1), (DISK, 3, 0), ("api/defined/v1/storage", 5, 1)]:
                event = {"Action": "pass", "Package": MODULE + pkg}
                events.extend([json.dumps(dict(event, Test="TestStore")), json.dumps(event)])
                profile.append(f"{MODULE}{pkg}/file.go:1.1,2.1 {count} {hits}")
            (root / "test-results.json").write_text("\n".join(events))
            (root / "coverage.txt").write_text("\n".join(profile))
            summary = markdown.storage_markdown(root)
        self.assertIn("| `storage/...` | 2 | 1 / 4 | 25.0% |", summary)
        self.assertIn("| `storage/bucket/disk` | 1 | 0 / 3 | 0.0% |", summary)

    def test_file_and_scan_counts_are_separate(self):
        group = {
            "group": "p512async",
            "indexdb": "pebble",
            "slice_size_bytes": 524288,
            "async_flush_chunk": True,
            "files": 2,
            "physical_chunks": 7,
            "proxy_responses": 1,
            "response_parts": 2,
            "upstream_calls": 3,
        }
        steps = [{"code": 206, "parts": [{}, {}]}]
        scans = {"p512async": {"requests": 2, "chunks": [{"index": 0}, {"index": 1, "bytes": 57}]}}
        summary = markdown.integrity_markdown(Results([group], steps, scans, {}))
        self.assertEqual(summary.count("<details>"), 2)
        self.assertEqual(summary.count("</details>"), 2)
        self.assertIn("| **合计** | | 2 | 7 | 1 | 2 | 3 |", summary)
        self.assertIn("| 512 KiB | Pebble · 异步 | 1 → 0 | 2 / 2 | 57 | HIT |", summary)

    def test_sparse_example_checks_actual_origin_ranges(self):
        chunks = [dict(index=i, start=i * 4, end=i * 4 + 3, bytes=4) for i in range(3)]
        obj = {
            "size": 12,
            "steps": [{"phase": "seed-1"}, {"phase": "seed-hit"}, {"phase": "complete", "upstream": 2}],
            "chunks": chunks,
            "upstream": [chunks[1], chunks[2], chunks[0]],
        }
        self.assertEqual(sparse_example(obj), {"size": 12, "tail": 4, "seeded": [1], "filled": [0, 2]})
        obj["upstream"][-1] = chunks[1]
        with self.assertRaisesRegex(AssertionError, "sparse GET"):
            sparse_example(obj)

    def test_sha256_example_uses_the_selected_chunk_and_all_four_sources(self):
        full, part = "a" * 64, "b" * 64
        selected = dict(index=1, start=524288, end=1048575, bytes=524288,
                        origin=part, upstream=part, disk=part, response=part)
        scan = dict(size=1048599, origin=full, disk=full, response=full, offline=full,
                    chunks=[{}, selected, {}])
        sparse = {"size": 1048599, "tail": 23, "seeded": [1], "filled": [0, 2]}
        with patch.object(markdown.random, "choice", return_value=selected) as choose:
            md = markdown.examples_markdown(Results([], [], {"p512": scan}, {"p512": sparse}))
        choose.assert_called_once_with(scan["chunks"])
        self.assertIn("| 完整 GET | 回填 | 已缓存 | 回填 |", md)
        self.assertIn("索引 1 · 524,288 字节", md)
        self.assertIn("bytes=524288-1048575", md)
        self.assertEqual(md.count(full), 4)
        self.assertEqual(md.count(part), 4)
        self.assertIn("| 实际回源 |", md)

    def test_failed_checks_do_not_claim_integrity(self):
        with patch.object(markdown, "storage_markdown", return_value="storage"):
            md, results = markdown.summarize(Path("."), Path("."), ["scan/p512.json <mismatch>"])
        self.assertIsNone(results)
        self.assertIn("验证未通过", md)
        self.assertIn("&lt;mismatch&gt;", md)
        self.assertNotIn("全部一致", md)
