# 全仓测试与缓存完整性报告

在仓库根目录运行一次即可构建临时服务、执行集成测试、校验文件并生成报告。

```sh
make test-report
```

需要 macOS 或 Linux、项目所需的 Go 工具链和 Python 3.9 及以上版本。Python 仅使用标准库，生成报告无需安装浏览器或中文字体。

集成测试固定访问 `/tmp/tavern.sock`。运行前请确认该路径空闲。脚本仅在测试期间创建指向临时套接字的符号链接，遇到已有路径会退出。无需提前启动 Tavern。临时配置将 verifier 回调指向本机，服务、PID 和缓存均独立于日常环境。

## 验证范围

1. **Go 全仓测试**。使用 `tests/config.test.yaml` 的临时副本，等服务就绪后执行 `go test -count=1 -json -coverprofile=… ./...`。包含仓库全部包，复用 CI 的测试摘要脚本。全仓语句覆盖率按原始 profile 汇总，另列 `go tool cover -func` 的结果。独立进程的执行不计入 Go 覆盖率。
2. **文件与分片**。使用本地 HTTP 源站和真实磁盘桶，校验源文件、回源正文、落盘文件、首次完整响应、热命中和停源重启命中的 SHA-256。包含分片边界、跨片、稀疏回填、重叠与多段 Range、16 路并发填充以及 130、4,096、4,097 片的位图边界。
3. **反序逐片回填**。对同一份 4 MiB + 12,345 字节的文件，按索引从大到小逐片请求。每片核对直连源站、实际回源、落盘和客户端响应，再按偏移拼接并校验停源重启后的完整命中。该轮串行请求的合并等待窗口为 1 毫秒，上一轮为 100 毫秒。

两轮都覆盖 Pebble 的 4、64、256、512、1,024 KiB 分片，另测 512 KiB 的 Pebble 异步刷写和 NutsDB。配置及用例在 [integrity.py](integrity.py) 的 `GROUPS` 和 `cases` 中。重启验证采用正常关闭，不模拟断电。

## Markdown 报告

本地运行 `make test-report` 后，用支持 GitHub Flavored Markdown 和 `<details>` 的编辑器预览输出目录中的 `test-summary.md`。在 GitHub Actions 中，下载 `test-report` 也能看到同名的完整报告。两者都通过 [summary.py](summary.py) 生成 Markdown。CI 按 [ci.py](ci.py) 中的 `EXCLUDED` 筛选包，本地测试覆盖全仓，因此包数和覆盖率可能不同。

1. **Go test report** 默认显示测试状态、耗时、包数、用例及子用例统计和语句覆盖率。点击摘要展开分包表。失败摘录单独列出。
2. **存储模块测试** 分别列出 `storage/...` 和其中的 `storage/bucket/disk` 的通过用例数及语句覆盖率。
3. **文件切片与逐片回填测试** 展开两张配置表可查看文件用例、落盘分片、代理响应、回源次数、逐片校验数和停源重启命中结果。
4. **文件与分片测试** 展示 512 KiB 分片的缺片回填示例、整文件 SHA-256 和一片随机样本的 SHA-256。每次从 Pebble 的 `p512` 反序回填结果中随机选一片展示，可用分片索引和字节范围在 `range-sha256.csv` 中核对。所有配置仍逐片校验。

## GitHub Actions

[Go 工作流](../../.github/workflows/go.yml) 在仓库根目录执行 `make build` 后，通过 `python3 -Bu tests/report/ci.py` 分步运行测试。CI 和本地共用 [run.py](run.py) 的临时服务、就绪检查和 Go 测试命令。

| 子命令 | 作用 |
|---|---|
| `test` | 筛选包，启动临时 Tavern，运行 Go 测试并保留退出码。写入 `test-results.json`、`test-stderr.log`、`coverage.txt` 和 `tavern.log`。 |
| `summary` | 读取当前目录的 Go 测试结果和环境变量 `TEST_OUTCOME`、`TEST_SECONDS`，向标准输出写入 Markdown。即使上一步失败也会执行。 |
| `storage` | Go 测试成功后复用 `bin/tavern`，执行两轮存储校验并生成 `bin/storage-report/summary.md`。 |

Go 摘要显示在 `build` 的 Actions Summary 中。push 时存储校验紧随 Go 摘要，PR 时存储校验显示在 `Go coverage report` 中，紧接与 `main` 的覆盖率比较。工作流将两部分合并到 `test-summary.md` 后上传。

校验失败会使 `build` 失败，摘要仍会列出失败项。下载 `test-report`，在 `bin/storage-report/` 下查看 `summary.md`、分组 JSON 和日志。全部校验通过后，该目录还包含 CSV 明细。

在仓库根目录运行 `python3 -B -m unittest discover -s tests/report` 可单独检查报告生成逻辑，无需启动 Tavern。

## 结果与排查

每次生成独立的 `bin/test-report/YYYYMMDD-HHMMSS/`，终端会打印 `report.html` 和 ZIP 的路径。报告可离线打开，需要 PDF 时可在浏览器中选择“打印 → 另存为 PDF”。默认的 `make` 和 `make clean` 会清理 `bin/`，需留存时请先保存 ZIP。

| 文件 | 内容 |
|---|---|
| `report.html` | 全仓覆盖率、文件与分片完整性校验的中文报告 |
| `Tavern-validation.zip`、`SHA256SUMS` | 本次报告、明细、日志和校验清单 |
| `test-summary.md`、`test-results.json`、`test-stderr.log` | Markdown 测试报告、Go 原始事件和诊断信息 |
| `coverage.html`、`coverage.txt`、`functions.txt` | 源码着色、语句覆盖和函数覆盖 |
| `matrix.csv`、`full-file-sha256.csv`、`disk-chunk-sha256.csv` | 第一轮分组统计、整文件和物理分片摘要 |
| `response-parts-sha256.csv`、`upstream-sha256.csv` | 第一轮响应区间和实际回源摘要 |
| `range-sha256.csv`、`range-assembly-sha256.csv` | 第二轮的逐片和整文件摘要 |
| `hash/`、`scan/` | 两轮各配置的 JSON 和服务日志 |

CSV 的 `index` 从 0 开始，`start` 与 `end` 为闭区间。多段响应的 `http_payload_sha256` 包含 MIME 边界，应按 `part_number` 比较 `origin`、`disk` 和 `response`。

测试或校验失败时，Make 返回非零状态。用例失败时报告列出失败项，原始记录保留在本次目录。构建或服务启动失败会提前终止。
