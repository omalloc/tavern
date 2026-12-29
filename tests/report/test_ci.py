import json
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import ci
from report import DISK, MODULE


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
            summary = ci.storage_markdown(root)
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
        with patch.object(ci, "export", return_value=([group], steps, scans)):
            summary = ci.integrity_markdown(Path("."))
        self.assertIn("| **合计** | | 2 | 7 | 1 | 2 | 3 |", summary)
        self.assertIn("| 512 KiB | Pebble · 异步 | 1 → 0 | 2 / 2 | 57 | HIT |", summary)
