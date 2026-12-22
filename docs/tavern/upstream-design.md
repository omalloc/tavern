# Tavern Upstream 模块设计

状态为评审稿。现状以 Tavern `e5205d2` 为基线。下文的 `groups`、`routes` 和配置示例属于拟议接口。

建议把所有出站 HTTP 请求接到一个 `upstream.Transport`。每条路由用有序的 `next_hops` 写明可访问的节点组。同一进程内遇到可共享的并发 MISS 时，由一个取数者选择节点、执行故障转移并写入缓存。这样既能保留现有 L3 Gateway，也能按域名逐步引入父缓存或由 Tavern 直连源站。

## 三种下一跳

| 运维意图 | 节点组角色 | 一次成功请求在哪里结束 |
| --- | --- | --- |
| 回指定上游 | `gateway` | 转发给已有 L3 Gateway 或反向代理，由它决定后续回源。适合已有源站鉴权、改写和负载均衡配置的域名。 |
| 回父 | `parent` | 父缓存 HIT 时直接返回，MISS 时由父节点按照自己的路由继续取数。边缘收到父节点的正常响应即结束此次取数。 |
| 回源 | `origin` | Tavern 连接路由列出的源站端点。可配置为第一选择，也可作为父组故障后的备用。 |

例如两个边缘节点同时 MISS 同一份资源，对象哈希让它们优先找到同一个父节点。父节点开启请求合并后，冷缓存下可以只访问一次源站。边缘仍记录本地 MISS，父节点返回的 `X-Cache` 另记入追踪。父节点正常返回的缓存 MISS 或业务 404 都不会触发边缘再向源站发一份请求。

ATS 的分层缓存把对象亲和性、父组切换和直连许可分开处理。Squid 的父节点配置也区分“优先回父”和“必须回父”。Tavern 用组顺序表达优先级，用路由里是否列出源站组表达直连许可。首版父节点采用反向代理入口，可对接配置成反向代理的 Tavern 或 ATS。Squid 的普通正向代理端口涉及 absolute-form 或 CONNECT，属于另一种接入协议。[ATS 分层缓存](https://docs.trafficserver.apache.org/en/10.1.x/admin-guide/configuration/hierarchical-caching.en.html)、[ATS 下一跳策略](https://docs.trafficserver.apache.org/en/10.1.x/admin-guide/files/strategies.yaml.en.html)、[Squid 缓存层级](https://wiki.squid-cache.org/Features/CacheHierarchy)

## 现有调用与接入点

| 当前行为 | 实施落点 |
| --- | --- |
| `main.go` 将 `upstream.address` 解析为节点，固定使用 `once.New()`。当前依赖的静态选择器取首个地址或上下文指定的节点。示例中的 `balancing: wrr` 没有参与这个选择。 | 在启动时构建并校验路由表。旧配置保留实际的首地址语义，选择新配置的部署才启用分组调度。[启动代码](../../main.go)、[配置结构](../../conf/conf.go) |
| `buildEndpoint` 从 `buildMiddlewareChain(nil)` 起链，caching 忽略传入的 `origin`，改用 `proxy.GetProxy()`。`doProxy` 同时负责出站、解释响应和准备写缓存。 | 由 server 将新 Transport 作为链底传入。常规 MISS、缺块、同步及后台再验证、预取、BYPASS 和非 GET/HEAD 均使用同一个出口。缓存处理器继续解释最终响应。[server](../../server/server.go)、[caching](../../server/middleware/caching/caching.go)、[再验证](../../server/middleware/caching/caching_revalidate.go) |
| 整对象已有带 `Vary` 检查的 `ObjectFlightGroup`，缺块已有可取区间并集的 `ChunkFlightGroup`。二者调用的 `doProxy` 还会开启代理层 singleflight，响应流使用管道分发。 | 保留对象匹配和缺块并集的语义。新路径每次取数仅登记在一个合并组中，Transport 的网络尝试不再嵌套 singleflight。[对象合并](../../server/middleware/caching/object_flight.go)、[缺块合并](../../server/middleware/caching/chunk_flight.go)、[现有代理](../../proxy/proxy.go) |
| `cloneRequest` 读取 `i-x-ups-addr` 注入 selector 上下文。集成测试用这个头指向临时源站。现有代理按选中地址拨号，连接池参数主要写在代码里。 | 新路由只访问配置端点。迁移时单独处理依赖动态地址的部署和测试，区分业务 Host、拨号地址与 TLS 名称。[请求构造](../../server/middleware/caching/internal.go)、[集成测试客户端](../../pkg/e2e/e2e.go) |

## 路由配置

```yaml
upstream:
  max_attempts: 3
  attempt_header_timeout: 2s
  retry_budget: 5s
  groups:
    l3:
      role: gateway
      endpoints: ["http://127.0.0.1:8000"]
    regional:
      role: parent
      endpoints:
        - "https://parent-a.example.net"
        - "https://parent-b.example.net"
    media:
      role: origin
      endpoints: ["https://media-origin.example.net"]
  routes:
    - name: licensed
      host: cdn.example.com
      path_prefix: /licensed/
      next_hops: [regional]
    - name: assets
      host: cdn.example.com
      next_hops: [regional, media]
    - name: direct
      host: media.example.com
      next_hops: [media]
    - name: existing-gateway
      next_hops: [l3]
```

路由从上向下取首个匹配项。使用业务 Host 的小写主机名匹配，去掉端口。`path_prefix` 按完整路径段匹配，`/licensed/` 包括该目录本身和子路径。匹配使用与接收端约定的规范化路径，遇到有歧义的编码分隔符或点段返回 400。无条件路由只能放在末尾。没有匹配项时业务请求返回 403。启动时拒绝重名路由、空端点组、未知角色、非法端点、悬空或重复组引用、非正次数或超时。每条路由最多有一个源站组，且须位于末尾。

| 示例请求 | 可观察到的行为 |
| --- | --- |
| `cdn.example.com/licensed/movie` | 仅可访问 `regional`。两个父节点都无法连接时，请求失败，源站连接数为零。 |
| `cdn.example.com/images/a.jpg` | 在预算内先尝试父组的不同节点，再尝试 `media`。首次成功即返回。 |
| `media.example.com/a.jpg` | 直接访问 `media`。 |
| 其他业务域名 | 发给 `l3`。Tavern 只负责到 Gateway 的这一跳。 |

父组按公开对象的根缓存键做一致性哈希，同一对象的 Range、再验证与不同变体优先到同一父节点。环使用规范化端点作为节点标识，沿环取得互异的备用节点，可复用现有 `Consistent.GetN`。Gateway 和源站组默认轮询，以轮询起点依次取其他健康节点。各组中的端点，以及同一路由允许的备用组，须能提供同一业务 Host 的等价内容。持久缓存沿用现有对象 ID，切换内容来源时应先处理旧缓存。[哈希环实现](../../storage/selector/hashring/consistent.go)、[现有对象键](../../server/middleware/caching/internal.go)

## 从入口到一次网络尝试

```mermaid
flowchart LR
    R[绑定路由] --> C[本地缓存]
    C -->|完整 HIT| H[返回客户端]
    C -->|可共享的 MISS、缺块或再验证| F[登记合并请求]
    F -->|取数者| T[upstream.Transport]
    C -->|独立取数| T
    T -->|gateway| G[L3 Gateway]
    T -->|parent| P[父缓存]
    T -->|origin| O[源站]
```

1. `main` 调用 `upstream.New(config, logger)`，将返回的 Transport 注入 HTTPServer。业务入口调用 `Transport.Bind(req)`，返回带路由计划的请求或匹配错误。计划包含路由标识、有序组和业务 URL，供缓存查找、合并与出站共用。完整 HIT 从本地返回。只有需要联网时才选择具体端点。插件的本地路由与 PURGE 使用原入口。
2. caching 中间件构建时创建一份 `upstream.Flights`，实例内请求共用。caching 将对象键、区间或验证器登记到合并组，并负责报告可共享性和存储提交结果。取数者经 `next.RoundTrip(req)` 执行整个尝试序列。直接转发和关闭合并的请求也走同一个 `http.RoundTripper`。Transport 负责端点选择、连接池、重试和状态反馈，存储读写留在 caching。
3. 每次尝试克隆请求，保留取消信号、原始转义路径、查询串、请求体和端到端头，清空出站 `RequestURI`，移除逐跳头及 `Connection` 点名的字段。`gateway` 和 `parent` 保留业务 Host。可信入口重写 `X-Forwarded-Proto`，父节点只从受信连接对端接收此值，结合 Host 还原业务对象的缓存键。源站 Host 默认取端点的主机名及端口，可在源站组用 `host_header` 配置虚拟主机。HTTPS 以端点主机名验证证书，DNS 名同时用于 SNI。
4. 拨号只使用被选端点。支持 `http://`、`https://` 和 `unix:///绝对路径`（套接字上传 HTTP，原始路径来自请求）。网络 URL 只接受 authority 和空路径或根路径。连接池按端点、协议及 TLS 身份隔离并复用，显式指定下一跳的 Transport 关闭环境代理和自动解压，3xx 原样交给上层。向源站发送前清理 Tavern/Gateway 内部控制头，只接受可信内部节点返回的缓存控制扩展。退出时随服务器排空在途请求并关闭空闲连接。
5. 节点使用集群内唯一的 `hostname` 作为 `Via` 标识。转发时追加本跳，每次重试从同一份入站链构造。入口在加入任何合并组前检查精确的节点标识，发现自己已在链中或超过约定跳数（首版 8）即返回 508。这样 A → B → A 会立即结束，不会等待 A 正在执行的同一笔取数。[HTTP Via 语义](https://www.rfc-editor.org/rfc/rfc9110.html#section-7.6.3)

### 故障转移

新模式的建议默认值与示例相同。3 次包含首次尝试，按端点的 `RoundTrip` 调用计数，覆盖一条路由的所有组。组内穷尽可用候选再进入下一组，已试端点去重，跳过已摘除节点不消耗次数。若预算已在父组用完，即使列出了源站也会结束本次取数。每次获取响应头限时 2 秒，整个重试序列共用 5 秒并服从更早的请求期限。这两个计时器针对可重试的无体请求，到最终响应头为止。流式正文由请求或取数上下文管理。

| 观测结果 | 本次取数的动作 |
| --- | --- |
| 无体 GET/HEAD 遇到连接失败、响应头前断开或单次超时 | 在剩余预算内试下一端点。证书校验失败终止并返回 502。 |
| 得到 502、503 或 504 | 仅当请求可重试、尚有候选和预算时，关闭这次响应体再换节点。否则返回该 HTTP 响应及其头和正文。带 `Retry-After` 的 503 直接返回。 |
| 得到 200、206、304、重定向、4xx 或其他 HTTP 状态 | 首个结果即交给缓存或调用方。只有缓存层解释 304、416 和错误页缓存策略。 |
| 有请求体或方法为 POST、PUT、PATCH、DELETE 等 | 使用第一个可用候选，只发起一次应用层尝试，保留上传流。客户端取消立即退出。 |
| 已把最终响应交给缓存写入器或下游，随后读正文出错 | 停止传输并通知缓存写入失败。客户端已接收的正文不能再拼上另一端点的字节。 |

首次拨号前无可用节点返回 503。实际尝试后的网络错误返回 502，等待上游超时返回 504。通过现有业务错误映射向客户端返回对应状态，避免落入 server 的通用 500。被动健康按端点记录实际尝试结果，建议连续 3 次连接失败或响应头超时后摘除 10 秒。冷却后只放行一个正常请求探测恢复，仍遵守该方法的重试规则。收到有效 HTTP 响应说明节点可达，单次 HTTP 状态重试和节点摘除分别计数。客户端取消不计节点故障。[现有错误出口](../../server/server.go)、[ATS 重试与摘除配置](https://docs.trafficserver.apache.org/en/10.1.x/admin-guide/files/strategies.yaml.en.html)

## 回上游请求合并

**首版采用一个取数者写缓存，等待者在提交后各读各的缓存。** 普通整对象 MISS 的首个客户端可立即流式接收。等待者不会拖住取数者，也无需在内存中复制整个对象。代价是同一大文件的等待者可能等到整笔写入完成才收到首字节。Squid 的 collapsed forwarding 同样先合并 MISS 或再验证，再判断响应能否服务各请求。ATS 的 read-while-writer 可作为后续缩短大文件等待的方案，前提是 bucket 能可靠发布已经写完的分块。[Squid 请求合并](https://www.squid-cache.org/Doc/config/collapsed_forwarding/)、[ATS 并发读写缓存](https://docs.trafficserver.apache.org/en/10.1.x/admin-guide/configuration/cache-basics.en.html#reducing-origin-server-requests-avoiding-the-thundering-herd)

| 工作 | 何时可以加入同一次取数 |
| --- | --- |
| 整对象 MISS | 基础键包括路由、业务 scheme/authority、转义路径及原始查询串、方法、任务类型、已知变体 ID，以及有效的 Range、条件头和缓存策略（含写入目标与 TTL）指纹。只接纳无体 GET 或 HEAD，两种方法分开。请求 ID 默认只用于追踪。取数键始终保留原始查询串，持久缓存忽略查询串要求业务保证内容等价。 |
| 缺块回填 | 在同一路由、对象变体、编码、对象版本和有效条件下，收集按 `md.BlockSize` 对齐的缺块区间。相同区间可直接共享。不同区间首版允许并集跨度最多 8 块，额外读取的空隙合计最多 1 块。超过边界则分批取数。发出后冻结覆盖范围，迟到者只能加入已覆盖的范围。 |
| 同步再验证、后台刷新 | 同一变体、同一组验证器的再验证可共用一次条件请求。304 只更新该版本的元数据，200 按新表示写入。预取与普通请求若对区间、响应或写入有不同要求，使用各自的任务类型。 |
| 私有或不可存储请求 | 带 Authorization、Proxy-Authorization、Cookie、请求体或请求 `no-store` 时单独转发，跳过共享缓存读写。BYPASS 及无法读回数据的 bucket 同样走独立取数。客户端要求 `no-cache` 时必须先验证。专属条件无法从现有元数据独立判定时也单独转发。 |

沿用 caching 的 `collapsed_request` 开关。新路径里 `collapsed_request_wait_timeout` 只表示缺块收集并集的最长窗口，设为零即可立即发送。完整对象的首个请求立即发起。共享取数持有独立于首个客户端的上下文，继承路由和追踪信息，受服务关闭及填充期限约束。每个等待者可以自行取消或超时。等待超时且未发出响应头时返回 504，本次超时不再另发回源请求。

**共享响应的发布顺序**

1. 首个调用登记后复查缓存，避免上一次取数恰好已提交。取数者拿到最终响应头后先判定公共可缓存性，用响应实际的 `Vary` 与各请求的头匹配。已知变体用现有 `varycontrol`，冷 MISS 等到响应头再分组。即使是追踪头，被列入 `Vary` 也参与匹配。不同表示各推选一个取数者。
2. `Vary: *`、`private`、`no-store`、含 `Set-Cookie` 或无法安全索引的变体，首版只交付单个请求，禁止发布共享条目。等待者释放后各自独立请求一次，绕过本轮合并。响应 `no-cache` 在再次使用前须验证。内部 TTL 覆盖和切换前已有的缓存条目也须通过共享检查。[RFC 9111 §4](https://www.rfc-editor.org/rfc/rfc9111.html#section-4)
3. 取数者驱动现有缓存写入链。整对象在 EOF、预期长度校验、异步写队列完成、文件关闭和索引成功后发出完成信号。HEAD 以元数据提交为准。缺块任务用已存强 ETag 发 `If-Range`，完整消费 206 并核对 `Content-Range`、总长与验证器，再发布并集。各调用者按自己的 Range 构造 206、`Content-Range` 和长度。若收到 200 或确认版本变化，尚未发响应的调用者可重新按完整表示取数或复用此次 200。已向客户端交付旧版本字节的请求必须中断。没有可靠验证器时按完整表示取数。[异步写入器](../../pkg/iobuf/savepart_async_reader.go)、[现有 Range 回填](../../server/middleware/caching/caching_fillrange.go)
4. 完成信号只携带结果和覆盖范围。等待者用自己的请求重新查变体、判断条件并打开独立 reader。未提交的块对读者不可见，文件关闭及 `Store` 错误须传回提交点。并发回填同一版本时，在对象锁内合并已完成的块位图。PURGE 或版本更替要在同一锁内作废在途写入资格，旧取数晚到时只能丢弃本次暂存块，不能复活旧索引。短读和写盘失败都要唤醒等待者。[现有分条资源锁](../../server/middleware/caching/locker.go)
5. 单个等待者离开只解除其登记。若首个客户端中途断开且仍有人等，由同一取数任务接管剩余 Body 并在取数期限内排空，任何时刻只有一个 reader 驱动写入。最后一个消费者离开就取消普通取数，后台预取或刷新由自己的期限负责。失败统一唤醒等待者，本轮的重试预算归取数者所有。限制在途键数与每键等待人数，到限时向新增请求返回 503，防止热点故障放大成同时回源。

### 父缓存响应的新鲜度

父缓存已消耗的 TTL 必须传递到边缘。假设父响应为 `Cache-Control: max-age=600`、`Age: 590`，传输耗时可忽略时，边缘最多再保鲜约 10 秒。caching 按 `Date`、`Age` 与请求/响应时间求初始年龄，按共享缓存的 `s-maxage`、`max-age` 或 `Expires` 得到新鲜寿命，再计算剩余时间。保留源响应的 Date 和初始年龄，HIT 时累加本地驻留时间。现有 `doProxy` 与 `postCacheProcessor` 会设置本地响应时间并生成 Age/Date，接入父节点时须同步调整 200、206 和 304 路径。[现有缓存响应处理](../../server/middleware/caching/processor.go)、[RFC 9111 §4.2](https://www.rfc-editor.org/rfc/rfc9111.html#section-4.2)

## 迁移与验收

1. **先接通路由。** 只有 `upstream.address` 的配置仍进旧路径。`groups/routes` 一起启用新路径，两种写法混用时报配置错误。先以单个 `gateway` 组接入现有 L3，核对 Host、重定向、TCP/Unix、连接池上限和取消行为。新配置使用 `max_conns_per_server`，兼容旧样例的拼写 `max_connections_per_server`，两者取值冲突时报错。Unix 端点需覆盖旧启动代码只取 URL.Host 而丢失套接字路径的情形。
2. **再开放回父与直连。** 先为一个业务域名启用父组，验证父 HIT、MISS、Age 和只回父路由的隔离。只有业务允许、源站 Host/TLS/鉴权与 Gateway 行为等价的路由才列出 `origin`。`i-x-ups-addr` 在新模式入口移除，依赖该头动态指定后端的部署先迁移到具名组。旧 e2e 继续走兼容路径，新测试用 `httptest` 端点构造路由。
3. **切换合并与观测。** 在新路径按 caching 开关启用单处合并。访问日志按请求记录路由、最终角色/端点、尝试序列、父缓存状态与合并等待耗时。沿用既有上游耗时和错误指标，按配置组及角色统计网络尝试和故障转移，按任务类型统计取数者、等待者、不可共享次数及等待时长分布。指标标签使用有限枚举及配置名称。灰度比较每千次 MISS 的父/源请求数、5xx、首字节 p95 及等待人数。回滚时，单个域名可切回 L3 组，整个节点可恢复旧配置和对应版本。

| 定向验收场景 | 通过条件 |
| --- | --- |
| 两个父节点和一个源站分别计数 | 模拟父 HIT 或父直接返回 404，源站计数均为 0。两个边缘同时请求同一冷对象，父也开启合并时，父到源站只取 1 次。首父故障、次父成功时每个父各 1 次。双父故障且预算足够时，允许直连的路由源站计数为 1，只回父路由为 0。 |
| 独立节点、传输与故障 | 两个边缘对同一对象选中同一健康首父。HTTPS 验证端点证书、父端看到业务 Host，Unix 收到原路径与查询。自环和两节点环均在入组合并前结束。POST 请求体只发送一次，响应中断不重试。 |
| 冷 MISS 与隔离 | 用屏障让 50 个并发公共 GET 重叠，同一变体只产生 1 次取数、1 次缓存写入，所有正文校验一致。gzip/br 各取一次。不同路由、私有响应、`Vary: *` 和不同请求条件不会串数据。 |
| 缺块与再验证 | 相邻范围及中间隔 1 块的现有用例仍可共用一次 206，各自范围与正文哈希正确，远距离缺块分批。父返回变化的 ETag、错误范围或截断响应均不能发布混合块。304 不重传正文，`Age: 590` 的示例不延长有效期。 |
| 取消、失败及兼容 | 慢等待者不阻塞其他人，首客户端断开后其余人仍可完成，最后一人取消可回收连接。模拟写盘失败、PURGE 与关闭服务时，所有等待者可退出。旧配置的首地址、动态测试源、既有对象键与 PURGE 行为可回归。 |

实施时先做 `./upstream`、`./server/middleware/caching` 的定向包测试，并对合并和摘除状态的并发用例使用 `-race`。端到端复用已有对象与 Range 合并断言，分别记录父端和源站的实际请求次数。[现有并发单测](../../server/middleware/caching/collapsed_forwarding_test.go)、[现有端到端用例](../../tests/all-features/caching/collapsed_forwarding_test.go)
