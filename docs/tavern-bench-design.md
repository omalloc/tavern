# Tavern 命中率与 QPS 压测设计

基于 Tavern `e40eae0` 的设计。首版已实现独立客户端、测试源站、冷热和自然访问模型、阶梯发压、指标采集和回归测试。下文的容量与阈值均为示例。

## 快速运行

在仓库根目录执行 `make build toolchain`。本地示例使用独立的内存缓存和测试源站，监听 `127.0.0.1:18080` 和 `127.0.0.1:18081`。在两个终端分别运行以下常驻进程。

```sh
# 终端 1
go run ./tests/mockserver -bench tests/benchmark/verify.yaml

# 终端 2
./bin/tavern -c tests/benchmark/tavern.yaml
```

在第三个终端依次运行所需的场景。以下场景共享相同的源站配置和对象大小，无需重启源站。也可以单独运行 `go test -count=1 ./tests/benchmark`，在临时端口上自动启动测试服务并核对计数。

```sh
./bin/tbench run -f tests/benchmark/verify.yaml
./bin/tbench run -f tests/benchmark/mixed.yaml
./bin/tbench run -f tests/benchmark/zipf.yaml
./bin/tbench run -f tests/benchmark/collapse.yaml
./bin/tbench run -f tests/benchmark/range.yaml
```

| 场景 | 检查内容 |
|---|---|
| [verify](../tests/benchmark/verify.yaml) | 预热 100 个热键，串行发出 1,000 次请求，校验全部正文，期望 900 次完整命中、100 次回源 |
| [mixed](../tests/benchmark/mixed.yaml) | 90% 热请求，500、1,000、2,000 QPS 各两轮，按每档通过情况报告最高合格档 |
| [zipf](../tests/benchmark/zipf.yaml) | 从空命名空间开始，在 20 万个对象中按 Zipf 分布访问，比较稳定期和测量期 |
| [collapse](../tests/benchmark/collapse.yaml) | 100 个并发请求访问一个新键，要求只回源一次。客户端 MISS 数受实际到达时间影响 |
| [range](../tests/benchmark/range.yaml) | 对 4 KiB 对象请求 1 KiB 的单段范围，逐次校验 206、Content-Range 和正文 |

### 10 万对象命中与淘汰

[专用 Tavern 配置](../tests/benchmark/tavern-eviction.yaml) 使用一个空内存桶，设置 `max_object_limit: 70000` 和 `max_size_bytes: 536870912`。[压测场景](../tests/benchmark/eviction.yaml) 中每个对象为 1 KiB，全部 10 万份正文约 97.7 MiB，因此对象数量会先达到上限。测试使用独立的 18082、18083 端口。先执行 `make build toolchain`，再在三个终端分别运行以下命令。

```sh
go run ./tests/mockserver -bench tests/benchmark/eviction.yaml
./bin/tavern -c tests/benchmark/tavern-eviction.yaml
./bin/tbench run -f tests/benchmark/eviction.yaml
```

1. **写入**。按固定种子打乱对象编号，48 并发请求 100,000 个不同 URL，每个 URL 恰好访问一次。跳过普通场景的校准键，避免额外占用一个名额。首轮全部为 MISS。
2. **复查**。按相同序列再发 100,000 次 GET，逐个检查正文和 `X-Cache`。测试源站收到 `X-Tbench-Probe: 1` 时返回 `Cache-Control: no-store`，防止缺失对象回填并挤出尚未检查的对象。
3. **对账**。通过 `/plugin/qs/disk` 检查复查前后的对象数，通过 `tr_tavern_cache_evictions_total{reason="object_limit"}` 核对首轮实际淘汰数。另查复查回源数、写入和淘汰增量。重复运行前重启专用 Tavern 清空内存桶。工具遇到非空桶会退出，避免清理已有数据。

本机一次实测中，首轮触发 30,000 次对象上限淘汰，复查命中 70,000 次，回源 30,000 次，复查期间没有写入缓存或淘汰对象。**复查命中率为 70%，两轮合计命中率为 35%。** 这组数据用于验证容量与淘汰行为，业务流量的命中率还取决于访问分布。

![10 万对象的复查命中和淘汰点阵图](./tavern/eviction-100k.png)

每个点对应一个对象，青绿色为命中，橙色为淘汰。顶部点阵按对象编号排列，底部按首轮调度顺序每 1,000 次分组。并发下请求完成和缓存写入的顺序可能不同于调度顺序。

`summary.json` 的 `eviction.fill` 记录首轮，`trials[0]` 记录复查。`objects.csv` 保存首轮调度序号、对象编号和复查状态，校验未通过时仍可排查。全部校验通过后生成可放大的 `eviction.svg`。调节容量时同步修改 Tavern 的 `max_object_limit` 和压测的 `checks.resident_objects`，后者只用于验收。

### 10 万对象按编号区间过期

如果要让 60%～90% 这一段连续过期，使用 [ttl-window.yaml](../tests/benchmark/ttl-window.yaml) 和 [tavern-ttl-window.yaml](../tests/benchmark/tavern-ttl-window.yaml)。专用内存桶的 `max_object_limit` 为 **200,000**，正文容量为 512 MiB，可以一次写完 100,000 个 1 KiB 对象。预期剩余对象数由区间计算，无需配置 70,000 的限额。

在仓库根目录执行 `make build toolchain`，再在三个终端依次启动源站、空桶 Tavern 和压测客户端。复测前重启这个专用 Tavern。

```sh
go run ./tests/mockserver -bench tests/benchmark/ttl-window.yaml
./bin/tavern -c tests/benchmark/tavern-ttl-window.yaml
./bin/tbench run -f tests/benchmark/ttl-window.yaml
```

客户端按编号从 1 到 100,000 调度，默认并发 48。若要让每次请求完成后再发下一次，可设 `load.max_inflight: 1`。源站对首轮所有响应设置相同的 `Cache-Control: public, max-age=3600`，通过优先级更高的 **响应头** `X-CacheTime` 指定每个对象的缓存秒数。源站省略 ETag 和 Last-Modified，避免过期后发起条件回源。

| 对象编号（含两端） | X-CacheTime | 实测复查结果 |
|---|---:|---:|
| 1～60,000 | 3,600 秒 | 60,000 HIT |
| 60,001～90,000 | 2 秒 | 30,000 MISS |
| 90,001～100,000 | 3,600 秒 | 10,000 HIT |

实测写完后桶内有 100,000 个对象，等待 2 秒后仍有 100,000 个。Tavern 在访问时检查过期，所以要测真实命中率仍需复查一轮。复查回源时，源站只返回 `Cache-Control: no-store` 作为缓存策略，防止回填。最终桶内剩 70,000 个对象，`tr_tavern_cache_expired_discards_total` 增加 30,000，容量淘汰为 0。**复查命中率为 70%，含首次写入的 200,000 次请求总命中率为 35%。**

![按对象编号排列的命中和过期点阵图](./tavern/ttl-window-100k.png)

修改 `origin.ttl_window.start_percent`、`end_percent` 和 `seconds` 即可调整短 TTL 区间和时长。区间按从 0 开始的位置计算，起点包含、终点不含，两个边界都向下取整。其余对象使用 `origin.max_age_seconds`，需覆盖写入、等待和复查的总耗时。变更后用同一份 YAML 重启测试源站和客户端。

`objects.csv` 保存每个对象首次写入的 `X-CacheTime` 和复查的 `X-Cache`。`summary.json` 的 `eviction.ttl_window` 记录区间、等待后的对象数、过期删除数和逐条比对结果。即使总命中率符合预期，只要过期位置或响应头不符，验收也会失败。通过后生成 `ttl-window.svg`，颜色来自实际复查状态。

### 调整场景

- `target.dial` 支持 TCP 地址或 Unix socket 绝对路径。`target.host` 是 HTTP Host，应使用业务域名。启用 `target.metrics` 后客户端用相同连接地址和 `Host: localhost` 采集 Tavern 的 `/metrics` 增量。
- `origin.url` 默认是 `http://127.0.0.1:18081`。源站根据该值监听，客户端直连 `/__bench/stats` 取快照。修改地址时也要修改 [Tavern 的 upstream.address](../tests/benchmark/tavern.yaml)。修改源站延迟、TTL、版本或对象大小后，用相同场景文件重新启动源站。同一组服务一次运行一个压测进程，避免其他请求污染计数。
- `workload.mode` 支持 `fixed_mix`、`uniform`、`zipf` 和上述专用的 `eviction`、`ttl_window`。固定比例场景中，纯冷将 `hot_fraction` 设为 0，纯热设为 1。普通场景可加入 `range: bytes=3-1026` 测试单段 Range。校准和热键预热始终执行完整 GET。自然访问模式通过 `objects` 指定对象数，Zipf 的 `exponent` 须大于 1。
- `load.mode: count` 按 `max_inflight` 并发执行 `requests` 次。容量淘汰与区间过期场景的写入、复查各执行 `requests` 次。`open` 按 `qps_steps` 定时发压。达到并发上限或超过 `max_schedule_lag`（默认 2 ms）的计划会跳过。每档、每轮使用独立路径。每个阶段停止发压后等待在途请求结束，再取源站快照，避免预热或稳定期流量混入测量期。
- [示例配置](../tests/benchmark/tavern.yaml) 将 `collapsed_request_wait_timeout` 设为 1 ms。对象合并和代理合并都可能等待该时长，比较不同版本时应保持配置一致。

### 查看报告

默认创建 `tbench-日期-时间` 目录，可使用 `-out <新目录>` 指定。退出码 0 表示全部通过，1 表示有阈值未通过，2 表示配置、校准或执行错误。

- `summary.json` 包含有效配置、每轮结果和最高合格档。`window.success_qps` 按窗口内完成时间计算，`late` 表示窗口结束后才完成的请求。命中率、延迟、源站差值和流量节省率包含这些尾部请求。`cache` 仅统计成功请求。`tavern_delta` 保留服务端指标标签。
- `intervals.jsonl` 在每个阶段结束后写入逐秒数据。用 `run` 关联汇总，`phase` 区分稳定期和测量期。通过 `inflight_at_end` 检查积压是否增长。配置 `checks.min_window_success_fraction` 可限制窗口内成功数占计划数的最低比例。
- 报告内配置的时长以纳秒表示，延迟分位数以微秒表示。分位数取直方图桶上界，P99 验收直接使用超过阈值的样本数。仅按配置的档位测试，所有档都通过时 `lower_bound` 为真。进一步确定容量需要提高最高档或细化档位。

精确的缓存来源字节计量、分层合并归因、在线版本切换与自动细化档位仍在后续计划中。

## 1. 分开回答三个问题

| 问题 | 固定条件 | 实验变量 | 产出 |
|---|---|---|---|
| 已知命中比例时能承载多少流量 | 热集已预热，冷请求永不复用，TTL 足够长，容量充足 | 目标 QPS | 不同冷热比例下的最大可持续成功 QPS |
| 给定业务流量时缓存策略有多有效 | 固定请求序列和时间间隔，使用低于饱和点的流量 | 容量、TTL、分片或迁移策略，每轮只改一个 | 命中率随时间的变化、稳态命中率、源站请求和流量 |
| 热点失效时能保护多少源站资源 | 相同的对象、源站延迟和并发到达序列 | 请求合并开关和等待超时 | 每轮实际回源次数、客户端 P99、超时和错包 |

第一种实验的热请求占比是输入，实际命中率仍然需要测量。第二种实验不预设命中率。按相同随机种子和全局序号生成访问序列，每次更换缓存命名空间，保证可复现且不复用上轮对象。

## 2. 组件和接口

- `cmd/tbench` 负责读取场景、启动阶段、输出摘要和退出码。加入 `make toolchain`。
- `internal/bench/workload` 按全局请求序号计算计划时间、对象 ID、大小、变体和 Range。先生成负载再分派，避免并发调度改变随机序列。对象内容和大小由对象 ID、版本和变体决定。同一版本的不同 Range 必须能拼回原文件。
- `internal/bench/runner` 负责开环定速、阶梯加压和突发并发，复用 Go HTTP Transport，支持 TCP 和 Unix socket，区分连接地址和 HTTP Host。关闭自动解压和重定向，默认不做应用层重试。读取完整响应体并关闭，记录首字节、完成时间、字节数和错误类型。
- `internal/bench/report` 按阶段、缓存状态和对象大小分组，使用分片计数器和可合并直方图。输出每秒 JSONL 和整轮 JSON。合并直方图后再算分位数，禁止对各秒 P99 求平均。
- 扩展 `tests/mockserver` 的独立压测模式。按路径返回确定性内容，设置显式 Cache-Control、ETag、Last-Modified，支持 Range、304、可控延迟和版本更新。禁用逐请求日志。统计业务请求数、状态码、实际写出正文大小及活跃请求数，排除管理请求。通过隔离实例或受限的本轮计数器取快照，避免把 URL、run ID 做成 Prometheus 标签。
- Tavern 先使用现有响应头和指标。后续补充服务端指标解释性能变化。压测机、Tavern 和源站正式测容量时分机部署，先直连压测源站确认余量。

## 3. 首个场景配置草案

```yaml
seed: 42
target:
  dial: 127.0.0.1:8080
  host: bench.example.test
  timeout: 3s
workload:
  mode: fixed_mix
  method: GET
  hot_keys: 1000
  hot_fraction: 0.90
  cold_keys: unique
  size_bytes: 4096
  warmup: all_hot
origin:
  max_age_seconds: 3600
  delay: 10ms
load:
  mode: open
  qps_steps: [1000, 2000, 4000, 8000]
  settle: 15s
  measure: 60s
  max_inflight: 1024
  repetitions: 3
checks:
  min_sent_fraction: 0.99
  max_error_fraction: 0.001
  max_p99: 50ms
  max_hit_deviation_pp: 1
  body_sample_fraction: 0.01
```

`origin` 由测试源站实现，Tavern 的上游指向该源站。每档独立准备缓存，预热、稳定期和测量期使用同一热集，冷集在全程保持唯一。示例最高档稳定期和测量期共写入约 60,000 个冷对象，加上热集共约 238.3 MiB 正文。若要排除淘汰，可给单轮空的 memory 桶配置 512 MiB 正文预算并检查对象数上限。该桶默认仅 100 MiB。重复测试应重置专用测试实例或另留容量，换路径仅能隔离命名，无法释放空间。

## 4. 单档执行

1. **校准**。使用独立路径，验证第一次 GET 为 MISS、再次读取为 HIT，校验长度和内容，确认源站只收到一次请求。确认 Host、Query 和 Vary 符合预期。用路径 `/bench/{run}/hot/{id}` 和 `/bench/{run}/cold/{seq}`，避开忽略 Query 导致的键冲突。
2. **准备**。固定比例场景按每 100 次请求中的热请求配额打乱顺序，完整 GET 预热热集并复查。TTL 要覆盖预热至测量结束，基线关闭模糊刷新和迁移。自然命中场景从空缓存开始，保留冷启动时间序列，另报稳态窗口。
3. **发压**。按绝对计划时间调度，请求完成速度不决定下一次发起时间。并发上限按目标 QPS × 预估平均耗时（秒）估算，再留余量。达到上限时记录错过的请求，避免无限排队或事后集中补发。记录调度延迟、连接等待和在途请求数。
4. **测量**。稳定期结束后启动正式统计。按完成时间统计窗口内成功吞吐。按发起阶段归属统计延迟、成功率和命中率，停止发压后限时等待未完成请求，单列尾部请求。源站按同一时间窗口取差值，另记延迟回源。小规模精确对账实验在独立阶段开始前和完成排空后取快照。
5. **判定**。示例要求发出率至少 99%、错误率至多 0.1%、完整响应 P99 不超过 50 ms，且没有持续增长的积压。固定比例场景还要检查命中率偏差和内容一致性。三轮均通过后，取最高合格档并报告该档成功 QPS 的中位数和范围。首次失败后在相邻档间细测。若所有档都通过，仅报告已验证下限。压测机落后或源站先饱和时标记受限原因，避免误报 Tavern 上限。

## 5. 统一口径

| 指标 | 定义 |
|---|---|
| 发出率 | 实际发起数 / 计划请求数，另列错过数与调度延迟 P99 |
| 成功 QPS | 窗口内成功完成的请求数 / 窗口秒数。校验预期状态、读到 EOF、长度和 Content-Range，抽样比对正文 |
| 错误率 | 失败请求数 / 实际发起数。超时、网络错误、非预期状态、短读和内容错误分开列 |
| 完整命中率 | 成功且为 HIT 或 HOT_HIT 的 GET 数 / 场景指定的全部成功 GET 数。BYPASS 和 UNKNOWN 留在分母并单列。可另报仅已知可缓存请求的命中率 |
| 回源请求比 | 源站实际收到的业务请求数 / 客户端实际发起数。合并可降低该值，补片等可能使其超过 1 |
| 回源流量节省率 | 1 − 源站发出正文总字节 / 客户端收到正文总字节。统一编码和统计窗口，分母为零记 N/A。扩读、预取或中止可能使结果为负 |
| 字节命中率 | 实际由已有缓存提供并交付的正文大小 / 全部交付正文大小。需要服务端按数据来源计量，未实现前留空 |
| 延迟和带宽 | 首字节及完整响应分别输出 P50、P95、P99。另报计划发起至完成的耗时、MiB/s 和状态分组样本数 |

按空白分隔取 X-Cache 首字段并精确匹配。PART_HIT、PART_MISS、REVALIDATE_HIT、REVALIDATE_MISS、MISS、PARENT_HIT、BYPASS 分开保留。缺失或不认识时标记 UNKNOWN，并对比例告警。多段 Range 单独成组，防止中间件拆出的子请求与一个客户端请求混算。

## 6. 回归与扩展场景

| 场景 | 实验设置与检查 |
|---|---|
| 可手算的回归 | 100 个热键预热后，串行发出 900 次热访问和 100 次独立冷访问。足够容量、无过期和后台任务、全成功时，期望 900 HIT、100 MISS、源站新增 100 次请求 |
| 纯热读与纯冷写 | 4 KiB、64 KiB、1 MiB 分档。记录成功 QPS 和带宽。分开测试 memory、native，以及磁盘数据是否已进入操作系统页缓存 |
| 自然访问 | 均匀和 Zipf 两种分布，对比工作集为缓存容量的 0.5、1、2、10 倍时的命中曲线。可追加热点迁移和脱敏访问日志回放 |
| 热点失效 | 同一新键同时到达 100 个 GET，源站延迟低于合并等待上限，再测超过上限。对比合并开关、源站请求数和响应一致性 |
| Range 补片 | 按实际分片大小 B，先缓存第一个整片，再读跨越前两片的范围，最后重复读取。检查 206、Content-Range、实际内容、源站 Range 和扩读字节 |
| 条件请求与版本 | TTL 到期后分别保持和修改 ETag，验证 304 复用、200 新内容。独立比较模糊刷新开关，观察后台回源 |
| 键隔离与异常 | Query、Vary、PURGE、源站慢响应及 5xx。以返回正确版本和故障恢复时间为主，避免将异常流量混入基准成绩 |

## 7. 仓库改动顺序

1. **先验证计数**。实现独立客户端、可计数源站、固定冷热比例、小规模回归与 JSON 报告。复用 `internal/protocol` 和 `api/defined/v1/storage` 的常量。`pkg/e2e/e2e.go` 的 Do 包含 100 ms 和 300 ms 固定等待，压测路径单独实现。
2. **再定位瓶颈**。在允许访问管理接口的位置采集 `/metrics` 增量。关注 `tr_tavern_cache_requests_total`、`tr_tavern_cache_fillrange_total`、`tr_tavern_upstream_request_duration_seconds_count`、`tr_tavern_cache_flush_failed_total` 和磁盘索引、淘汰、迁移指标。结合 CPU、GC、网卡和磁盘队列排查。上游耗时在 client.Do 返回时记录，未包含完整正文读取。
3. **补齐归因**。`proxy/proxy.go` 内 MaxConnsPerHost 当前固定为 100，建议可配置并记录生效值。在对象和分片合并处各自计数主请求、共享请求和等待超时。代理层已有合并计数只覆盖该层。为缓存交付路径增加按来源统计的正文计数，处理 Range 裁剪、请求合并和客户端中断，避免重复累计。
4. **完善自动化**。使用独立的基准配置，记录版本、配置摘要、硬件、并发、随机种子、对象分布和日志开关。普通 CI 验证正确性，固定硬件上做容量回归。保留原始分档数据，避免只保留最高值。
