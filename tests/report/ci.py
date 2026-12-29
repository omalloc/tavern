"""Run the Go test, summary and storage steps of the GitHub Actions workflow."""

import argparse
import os
import signal
import subprocess
import tempfile
from pathlib import Path

from integrity import check, run_integrity
from run import run_go_tests
from summary import go_markdown, summarize

# These packages are built separately or excluded from the CI coverage baseline.
EXCLUDED = (
    ".", "./api/defined/v1/middleware", "./api/defined/v1/plugin", "./api/defined/v1/qs",
    "./cmd/tbench", "./cmd/tq", "./pkg/e2e", "./pkg/encoding/cobr", "./pkg/encoding/json",
    "./tests/mockserver/...",
)


def ci_packages():
    def packages(*patterns):
        return subprocess.check_output(["go", "list", *patterns], text=True).splitlines()

    excluded = set(packages(*EXCLUDED))
    included = [name for name in packages("./...") if name not in excluded]
    check(included, "no Go packages selected for CI")
    return included


def run_ci_tests():
    packages = ci_packages()
    print(f"Testing {len(packages)} Go packages")
    with tempfile.TemporaryDirectory(prefix="tvci-", dir="/tmp") as tmp:
        code, elapsed = run_go_tests(Path("bin/tavern").resolve(), Path(tmp), Path.cwd(), packages)
    if output := os.environ.get("GITHUB_OUTPUT"):
        with Path(output).open("a") as stream:
            print(f"duration={round(elapsed)}", file=stream)
    return code


def verify_storage():
    out = Path("bin/storage-report")
    out.mkdir()
    failures = run_integrity(Path("bin/tavern").resolve(), out)
    markdown, _ = summarize(Path.cwd(), out, failures)
    markdown += "\n分组记录与日志见 **test-report** 中的 `bin/storage-report/`。文件与分片见 `hash/`，反序逐片回填见 `scan/`。\n"
    (out / "summary.md").write_text(markdown)
    return 1 if failures else 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("step", choices=("test", "summary", "storage"), nargs="?", default="storage")
    step = parser.parse_args().step
    if step == "test":
        return run_ci_tests()
    if step == "summary":
        outcome = os.environ.get("TEST_OUTCOME", "unknown")
        print(go_markdown(Path.cwd(), outcome, os.environ.get("TEST_SECONDS")), end="")
        return 0
    return verify_storage()


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    raise SystemExit(main())
