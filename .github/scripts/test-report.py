"""Summarize go test -json and its statement coverage for GitHub Actions."""

import html
import json
import os
from collections import Counter, defaultdict, deque
from pathlib import Path


def coverage():
    profile = Path("coverage.txt")
    if not profile.exists():
        return {}
    total = Counter()
    covered = Counter()
    with profile.open() as lines:
        next(lines, None)  # mode
        for line in lines:
            location, statements, hits = line.rsplit(maxsplit=2)
            for key in (location.rpartition("/")[0], "total"):
                total[key] += int(statements)
                if int(hits):
                    covered[key] += int(statements)
    return {k: f"{100 * covered[k] / n:.1f}%" for k, n in total.items() if n}


def report():
    print("## Go test report\n")
    outcome = os.environ.get("TEST_OUTCOME", "unknown")
    seconds = os.environ.get("TEST_SECONDS")
    duration = f" · {seconds}s" if seconds else ""
    print(f"**Test step** {outcome}{duration}\n")
    results = Path("test-results.json")
    if not results.exists():
        print("No test results. Check the build and server startup logs.")
        return

    packages = defaultdict(Counter)
    status = {}
    logs = defaultdict(lambda: deque(maxlen=40))
    failures = []
    with results.open() as lines:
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
                elif action != "build-fail":
                    status[package] = (action, event.get("Elapsed", 0))
                # A package failure usually repeats its test or compiler diagnostics.
                detail = test or action == "build-fail" or not (
                    event.get("FailedBuild") or packages[package]["fail"]
                )
                if action in ("fail", "build-fail") and detail and len(failures) < 20:
                    failures.append((f"{package} {test}".strip(), "".join(logs[key])[-6000:]))
                logs.pop(key, None)

    totals = sum(packages.values(), Counter())
    cov = coverage()
    names = sorted(packages.keys() | status.keys())
    print(f"**Packages** {len(names)} · **Tests** {sum(totals.values())} (including subtests) · "
          f"{totals['pass']} passed · {totals['fail']} failed · {totals['skip']} skipped · "
          f"**Coverage** {cov.get('total', '—')}\n")
    print("| Package | Status | Passed | Failed | Skipped | Coverage | Time |")
    print("|---|---|---:|---:|---:|---:|---:|")
    for package in names:
        c = packages[package]
        name = package.removeprefix("github.com/omalloc/tavern/")
        result, elapsed = status.get(package, ("incomplete", 0))
        print(f"| {name} | {result} | {c['pass']} | {c['fail']} | {c['skip']} "
              f"| {cov.get(package, '—')} | {elapsed:.2f}s |")

    stderr = Path("test-stderr.log")
    if stderr.exists() and stderr.stat().st_size and outcome != "success":
        failures.insert(0, ("Go diagnostics", stderr.read_text(errors="replace")[-6000:]))
    if failures:
        print("\n### Failure excerpts\n")
        for name, output in failures:
            print(f"<details><summary>{html.escape(name)}</summary>\n")
            print(f"<pre>{html.escape(output)}</pre>\n</details>\n")
    print("\nDownload **test-report** for full logs and available coverage files.")


if __name__ == "__main__":
    report()
