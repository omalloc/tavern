"""Run the full Go suite and both disk integrity passes from the repository root."""

import contextlib
import http.server
import json
import logging
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import zipfile
from datetime import datetime
from pathlib import Path

from integrity import GROUPS, check, proxy, run_group, serve, sha
from report import render

ROOT = Path(__file__).resolve().parents[2]
E2E_SOCKET = Path("/tmp/tavern.sock")


class Verifier(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()

    def log_message(self, *args):
        pass


@contextlib.contextmanager
def test_server(binary, work, out):
    with serve(Verifier) as sink:
        config = (ROOT / "tests/config.test.yaml").read_text()
        # Tavern unlinks its configured socket on startup. Only hand it a private path.
        addr = work / "proxy.sock"
        for old, new in [
            (str(E2E_SOCKET), str(addr)),
            ("/tmp/tavern.pid", str(work / "tavern.pid")),
            ("https://crc-svc.omalloc.com/receive", f"http://127.0.0.1:{sink.server_port}/receive"),
        ]:
            check(config.count(old) == 1, f"check tests/config.test.yaml, expected one {old}")
            config = config.replace(old, new)
        (work / "config.yaml").write_text(config)
        (work / "logs").mkdir()
        try:
            E2E_SOCKET.symlink_to(addr)
        except FileExistsError:
            raise RuntimeError(f"{E2E_SOCKET} already exists, refusing to replace it") from None
        try:
            with proxy(binary, work, out / "tavern.log"):
                yield
        finally:
            if E2E_SOCKET.is_symlink() and E2E_SOCKET.readlink() == addr:
                E2E_SOCKET.unlink()


def go_tests(binary, work, out):
    profile = out / "coverage.txt"
    with test_server(binary, work, out):
        start = time.monotonic()
        with (out / "test-results.json").open("w") as log, (out / "test-stderr.log").open("w") as err:
            tests = subprocess.run(
                ["go", "test", "-count=1", "-json", f"-coverprofile={profile}", "./..."],
                stdout=log,
                stderr=err,
                check=False,
            )
        elapsed = time.monotonic() - start
    (out / "elapsed.txt").write_text(f"{elapsed:.2f}\n")
    outcome = "failure" if tests.returncode else "success"
    with (out / "test-summary.md").open("w") as summary:
        subprocess.run(
            [sys.executable, ROOT / ".github/scripts/test-report.py"],
            cwd=out,
            stdout=summary,
            check=True,
            env={**os.environ, "TEST_OUTCOME": outcome, "TEST_SECONDS": str(round(elapsed))},
        )
    print(f"go test {outcome} ({elapsed:.2f}s)")
    if profile.exists():
        subprocess.run(["go", "tool", "cover", f"-html={profile}", "-o", out / "coverage.html"], check=True)
        with (out / "functions.txt").open("w") as funcs:
            subprocess.run(["go", "tool", "cover", f"-func={profile}"], stdout=funcs, check=True)
    return tests.returncode


def environment():
    version, system, arch = subprocess.check_output(
        ["go", "env", "GOVERSION", "GOOS", "GOARCH"], text=True
    ).split()
    info = {
        "date": time.strftime("%Y.%m.%d"),
        "go": version,
        "platform": f"{system}/{arch}",
        "branch": "本地源码",
        "revision": "未记录提交",
    }
    if shutil.which("git") and (ROOT / ".git").exists():

        def git(*args):
            return subprocess.check_output(["git", *args], text=True).strip()

        info["revision"] = git("rev-parse", "--short", "HEAD") + (
            " + 工作区" if git("status", "--porcelain") else ""
        )
        info["branch"] = git("branch", "--show-current") or "HEAD"
    return info


def archive(out):
    files = [
        p
        for p in sorted(out.rglob("*"))
        if p.is_file() and not p.is_symlink() and p.name != ".DS_Store"
    ]
    manifest = out / "SHA256SUMS"
    manifest.write_text("".join(f"{sha(p.read_bytes())}  {p.relative_to(out)}\n" for p in files))
    path = out / "Tavern-validation.zip"
    with zipfile.ZipFile(path, "w", compression=zipfile.ZIP_DEFLATED) as bundle:
        for p in files + [manifest]:
            bundle.write(p, p.relative_to(out))
    print(path)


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


def main():
    os.chdir(ROOT)
    out = ROOT / "bin/test-report" / datetime.now().strftime("%Y%m%d-%H%M%S")
    out.mkdir(parents=True, mode=0o700)
    print(f"Results in {out}")
    info = environment()
    failures = []
    with tempfile.TemporaryDirectory(prefix="tvtest-", dir="/tmp") as tmp:
        work = Path(tmp)
        binary = work / "tavern"
        print("Building Tavern and running go test ./...")
        subprocess.run(
            ["go", "build", *sys.argv[1:], "-o", binary, "."],
            check=True,
            env={**os.environ, "CGO_ENABLED": "0"},
        )
        info["binary_sha256"] = sha(binary.read_bytes())
        (out / "environment.json").write_text(json.dumps(info, ensure_ascii=False, indent=2))
        if go_tests(binary, work, out):
            failures.append("Go 测试失败，详见 test-summary.md 和 test-stderr.log")
        failures.extend(run_integrity(binary, out))
    render(out, info, failures)
    print(out / "report.html")
    archive(out)
    if failures:
        raise SystemExit("\n".join(failures))


if __name__ == "__main__":
    # Unwind context managers on termination so the temporary E2E socket link is removed.
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    main()
