# Range 补块时响应体截断与 MD5 不一致

Tavern 在 `cc7f243` 上可复现此问题，修复已合入提交 `02dd8ec`。

当缓存中有多个不连续的缺块时，Tavern 可能返回 HTTP `200` 和正确的 `Content-Length`，但客户端只收到第一组回源块和缓存块。此次复现中，**应返回 3,158,073 字节，实际只收到 1,048,576 字节**。客户端报 `unexpected EOF`，响应体 MD5 与源文件不一致。跨越多个缺块的 `206` 响应也可能被截断。

## 复现步骤

[TestRangeFillMultipleGapsMD5](../tests/all-features/range/range_fill_test.go) 按[测试配置](../tests/config.test.yaml)设置的 512 KiB 分块大小，生成一个包含 6 个完整块和 12,345 字节尾块的随机文件。块编号从 0 开始。所有请求使用同一缓存键，源站设置 `Cache-Control: max-age=600`，避免测试期间触发过期刷新。

| 步骤 | 客户端 GET 请求 | HTTP 状态码 | 预期 `X-Cache` | 源站应收到的块编号 |
|---|---|---|---|---|
| 1 | `Range: bytes=524288-1048575` | 206 | `MISS` | 1 |
| 2 | `Range: bytes=1572864-2097151` | 206 | `PART_MISS` | 3 |
| 3 | `Range: bytes=2621440-3145727` | 206 | `PART_MISS` | 5 |
| 4 | 去掉 `Range`，请求整个文件 | 200 | `PART_HIT` | 0、2、4、6，各一次 |
| 5 | 再次请求整个文件 | 200 | `HIT` | 无 |

第 4 步是触发点。四个回源请求可以乱序到达，Tavern 必须按文件偏移拼接响应。默认补块策略会将第 6 块的回源请求对齐到 `bytes=3145728-3670015`，源站按实际文件末尾返回 `bytes 3145728-3158072/3158073`。

同一份样本在第 4 步的实测结果如下。回归测试每次重新生成文件，以当次源文件的 MD5 为准。

| 对比项 | 修复前 | 修复后 |
|---|---|---|
| `Content-Length` | 3,158,073 | 3,158,073 |
| 客户端读到的字节数 | 1,048,576 | 3,158,073 |
| 源文件 MD5 | `34b84a2b33aba5e05f2267ac68163931` | `34b84a2b33aba5e05f2267ac68163931` |
| 响应体 MD5 | `3ec23ff01908943d8b42041325ac6bc8` | `34b84a2b33aba5e05f2267ac68163931` |

## 为什么恰好只返回了 1 MiB

[getContents](../server/middleware/caching/internal.go) 把缺失块的回源流与紧随其后的缓存块组合成一个内层 `partsReader`。[lazilyRespond](../server/middleware/caching/caching.go) 再将各组按顺序拼成外层响应体。

```text
外层 partsReader
├── 内层 [回源 0][缓存 1]  ← 旧逻辑在这里停止，已发送 2 × 524,288 字节
├── 内层 [回源 2][缓存 3]
├── 内层 [回源 4][缓存 5]
└── 尾块 [回源 6]
```

[HTTP 服务](../server/server.go) 通过 `io.CopyBuffer` 发送响应。由于 `partsReader` 实现了 `io.WriterTo`，复制时会调用 [partsReader.WriteTo](../pkg/iobuf/part_reader.go)。旧实现收到第一个内层读取器返回的 `io.EOF` 后立即从外层返回，后续分段没有写给客户端。服务端日志中可看到长度冲突。

```text
copied 1048576 response body bytes to client, conflict Content-Length 3158073 bytes
```

修复后，外层读取器遇到内层的 `io.EOF` 时，**只结束当前分段，继续复制下一段**。其他复制错误和关闭错误仍会中止传输。

原单测直接用 `io.ReadAll` 读取中间件返回的对象，只覆盖了 `Read` 路径。现在单测使用与 HTTP 服务一致的 `io.CopyBuffer`。E2E 测试则在客户端读取实际收到的字节，分别检查读取错误、长度和 MD5。

## 同一提交修复的缓存状态问题

### 并发补块时保留每个已完成的块

多个回源任务和前台响应曾共用可变的 `Caching` 状态，可能并发修改请求头、元数据和分块位图。如果每个任务只保存自己的位图副本，后写入的索引还可能覆盖其他任务已完成的块。

- [cloneForBackground](../server/middleware/caching/internal.go) 在启动后台任务前复制请求和对象元数据。如果对象有 Vary 根索引，也一并复制其元数据。补块请求单独设置 `Range`，保留原始客户端请求头供 Vary 选择使用。
- [flushbufferSlice](../server/middleware/caching/caching.go) 通过 `rangeFills` 在同一响应的补块任务间共享完成位图。写入索引前在锁内合并位图并串行保存。异步写入模式在完成检查前合并，关闭时再次合并并保存。
- 合并仅作用于同一响应内、对象 ID 一致且未检测到文件变化的补块任务。该锁不跨客户端请求共享。

### 后台刷新收到 502 时保留有效缓存

另一个复现场景中，后台刷新收到 `502` 和 `Content-Length: 0`。[文件变化检测](../server/middleware/caching/caching_filechanged.go) 将错误响应的长度与原文件长度比较，误判文件已变更并删除缓存。后续请求失去了原 ETag，无法按预期发起条件回源。

现在，后台刷新或补块收到 4xx、5xx 响应时，如果源站没有通过 `i-x-ct-code: 1` 显式启用错误码缓存，[doProxy](../server/middleware/caching/caching.go) 会在更新元数据和检测文件变化前返回错误。[异步刷新](../server/middleware/caching/caching_revalidate.go) 使用独立的请求和元数据副本。原缓存保留已有的过期时间，到期后仍按原规则同步重验证。

## 回归验证

在仓库根目录运行定向单测。[TestConcurrentRangeFills](../server/middleware/caching/caching_chunkpart_test.go) 检查响应字节、已保存的完整位图和完成事件次数。[TestAsyncRevalidateKeepsCacheOnUpstreamError](../server/middleware/caching/caching_fuzzy_test.go) 直接模拟后台 502，检查缓存完整性、ETag 和过期时间。

```bash
go test -race -count=1 -run '^(TestConcurrentRangeFills|TestAsyncRevalidateKeepsCacheOnUpstreamError)$' ./server/middleware/caching
```

E2E 测试需要运行中的 Tavern。以下启动命令使用仓库的测试配置，需确保 `/tmp/tavern.sock` 未被其他实例占用。该配置启用了外部上报插件 `verifier`。如需与本次本地验证一致，可复制配置、移除 `verifier` 插件及其选项，再将 `-c` 参数改为副本路径。

```bash
go run . -c ./tests/config.test.yaml
```

服务就绪后，在另一个终端运行多处补块和[过期重验证](../tests/all-features/range/range_normal_test.go)用例。

```bash
go test -count=1 -v -run '^(TestRangeFillMultipleGapsMD5|TestRangeExpiredRefresh)$' ./tests/all-features/range
```

### 验证结果

- 仅换回旧版 `partsReader` 就能复现第 4 步的截断和 MD5 不一致。
- 修复后，内存缓存通过了多处补块用例。磁盘缓存下，`async_flush_chunk` 和 `collapsed_request` 的四种开关组合也均通过。第 5 步全部命中且没有额外回源。
- 另行验证了后台刷新返回 200、304 和 502 的场景。收到 502 后，过期前的 Range 请求仍为 `HIT`，到期后源站返回 304，客户端收到 `REVALIDATE_HIT`，两次响应体的 MD5 均与源文件对应区间一致。
