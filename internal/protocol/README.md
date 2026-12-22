## Protocol Custom

> Protocol custom header, all Key start with `Protocol` or `Internal`, like `ProtocolRequestIDKey = "X-Request-ID"`


### Generate protocol code
```shell
$ go generate ./...
```


### ProtocolRequestIDKey

Set request id

### ProtocolForceStoreMemory

force store in memory

### ProtocolCacheStatusKey

Response cache status with name, like X-Cache: HIT from memory

### ProtocolPrefetchCacheKey

Prefetch cache, value 1 mean prefetch, 0 mean not prefetch

### ProtocolPrefetchCacheTime

Set force `Cache-Control` Cache time, value is seconds, like `CacheTime: 60` mean `Cache-Control: max-age=60`

### InternalTraceKey

Internal trace key, value is 1 or 0, 1 mean enable trace, 0 mean disable trace

### InternalStoreUrl

The `i-x-store-url` request header overrides the base cache key without changing the upstream URL.
For example, `i-x-store-url: http://example.com/app.apk?v=2` keeps `?v=2` even when
`include_query_in_cache_key` is disabled. Vary still distinguishes variants.
Only allow trusted proxies to set this header.

### InternalSwapfile

Show response swapfile info, debug now!

### InternalFillRangePercent

Set fill range percent, value is int, like `InternalFillRangePercent: 50` mean fill 50% of response

### InternalCacheErrCode

Set force cache error code, value is int, like `InternalCacheErrCode: 1` mean force cache errcode like > 400

### InternalUpstreamAddr

Dynamic set upstream addr, value is string, like `InternalUpstreamAddr: [IP_ADDRESS]`
