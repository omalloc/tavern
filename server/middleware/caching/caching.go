package caching

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kelindar/bitmap"

	"github.com/omalloc/tavern/api/defined/v1/event"
	configv1 "github.com/omalloc/tavern/api/defined/v1/middleware"
	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/pkg/iobuf"
	"github.com/omalloc/tavern/pkg/iobuf/ioindexes"
	"github.com/omalloc/tavern/pkg/traces"
	xhttp "github.com/omalloc/tavern/pkg/x/http"
	"github.com/omalloc/tavern/proxy"
	"github.com/omalloc/tavern/server/middleware"
	storagev1 "github.com/omalloc/tavern/storage"
)

const BYPASS = "BYPASS"

var keyMap = map[string]struct{}{
	"Content-Range":  {},
	"Content-Length": {},
}

type Duration string

func (r Duration) AsDuration() time.Duration {
	d, _ := time.ParseDuration(string(r))
	return d
}

type cachingOption struct {
	IncludeQueryInCacheKey      bool     `json:"include_query_in_cache_key" yaml:"include_query_in_cache_key"`
	FuzzyRefresh                bool     `json:"fuzzy_refresh" yaml:"fuzzy_refresh"`
	FuzzyRefreshRate            float64  `json:"fuzzy_refresh_rate" yaml:"fuzzy_refresh_rate"`
	CollapsedRequest            bool     `json:"collapsed_request" yaml:"collapsed_request"`
	CollapsedRequestWaitTimeout Duration `json:"collapsed_request_wait_timeout" yaml:"collapsed_request_wait_timeout"`
	ObjectPoolEnabled           bool     `json:"object_pool_enabled" yaml:"object_pool_enabled"`
	ObjectPollSize              int      `json:"object_poll_size" yaml:"object_poll_size"`
	SliceSize                   uint64   `json:"slice_size" yaml:"slice_size"`
	FillRangePercent            uint64   `json:"fill_range_percent" yaml:"fill_range_percent"`
	VaryLimit                   int      `json:"vary_limit" yaml:"vary_limit"`
	VaryIgnoreKey               []string `json:"vary_ignore_key" yaml:"vary_ignore_key"`
	Hostname                    string   `json:"hostname" yaml:"hostname"`
	AsyncFlushChunk             bool     `json:"async_flush_chunk" yaml:"async_flush_chunk"`
	// events.
	publish func(ctx context.Context, payload event.CacheCompleted) `json:"-" yaml:"-"`
}

func init() {
	middleware.Register("caching", Middleware)
}

// Middleware initializes a middleware component based on the provided configuration and returns the middleware logic.
func Middleware(c *configv1.Middleware) (middleware.Middleware, func(), error) {
	hostname, _ := os.Hostname()
	opts := &cachingOption{
		VaryLimit:         100,
		Hostname:          hostname, // 默认从系统获取主机名, 可通过
		ObjectPoolEnabled: false,
		ObjectPollSize:    20000,
		SliceSize:         1048576, // 切片大小 默认1MB, 从配置文件 storage.slice_size 配置
		FillRangePercent:  100,     // Range 默认填充百分比, 参考 fillRange 处理器对百分比的计算
		AsyncFlushChunk:   false,   // 即刻写出chunk索引 功能（会增加 indexdb io）
	}
	if err := c.Unmarshal(opts); err != nil {
		return nil, middleware.EmptyCleanup, err
	}

	log.Infof("middleware.caching init slice_size %d", opts.SliceSize)

	processor := NewProcessorChain(
		// Cache-State
		NewStateProcessor(),
		// Cache Prefetch
		NewPrefetchProcessor(),
		// Vary
		NewVaryProcessor(
			WithVaryMaxLimit(opts.VaryLimit),
			WithVaryIgnoreKeys(opts.VaryIgnoreKey...),
		),
		// ETag/Last-Modified If-Match Validation
		NewRevalidateProcessor(),
		// ETag/Last-Modified/ContentLength Changed
		NewFileChangedProcessor(),
		// Range fill
		NewFillRangeProcessor(
			WithFillRangePercent(int(opts.FillRangePercent)),
			WithChunkSize(opts.SliceSize),
		),
	).fill()

	// register event.
	opts.publish = event.NewPublish[event.CacheCompleted](
		event.NewTopicKey[event.CacheCompleted](event.CacheCompletedKey),
	)

	return func(origin http.RoundTripper) http.RoundTripper {

		proxyClient := proxy.GetProxy()
		store := storagev1.Current()

		// Flight groups for collapsed forwarding at object and chunk level.
		// These mirror Squid's collapsed_forwarding: one origin request
		// serves many waiting clients.
		objectFlight := &ObjectFlightGroup{}
		chunkFlight := &ChunkFlightGroup{}

		return middleware.RoundTripperFunc(func(req *http.Request) (resp *http.Response, err error) {
			// only cache GET/HEAD request
			if req.Method != http.MethodGet && req.Method != http.MethodHead {
				// discard RequestURI for proxy client
				req.RequestURI = ""
				return proxyClient.Do(req, false, time.Millisecond)
			}

			// find indexdb cache-key has hit/miss.
			caching, err := processor.preCacheProcessor(proxyClient, store, opts, req)

			// TODO: object pool
			// 	reuse (wrapper Body.Close() call object reset and put Pool.)
			//defer func() {
			//	caching.reset()
			//	cachingPool.Put(caching)
			//}()

			// Wire up chunk-level collapsed forwarding.
			caching.chunkFlight = chunkFlight

			// During an upgrade the empty bucket must never start a cache writer.
			if err != nil || caching.cacheStatus == storage.BYPASS {
				if err != nil {
					caching.log.Warnf("Precache processor failed: %v BYPASS", err)
				}
				cacheRequestTotal.WithLabelValues(BYPASS, storage.TypeEmpty).Inc()
				traces.FromContext(req.Context()).CacheStatus = BYPASS
				resp, err = proxyClient.Do(cloneRequest(req), false, time.Millisecond)
				if resp != nil {
					xhttp.RemoveHopByHopHeaders(resp.Header)
					resp.Header.Set(protocol.ProtocolCacheStatusKey, BYPASS)
				}
				return
			}

			defer func() {
				cacheRequestTotal.WithLabelValues(caching.cacheStatus.String(), caching.bucket.StoreType()).Inc()
			}()

			// cache HIT
			if caching.hit {
				resp, err = caching.respondFromCache(req)
				if !errors.Is(err, errIncompleteReplica) {
					return resp, err
				}
				caching.hit = false
				caching.cacheStatus = storage.CachePartMiss
			}

			// full MISS — use object-level collapsed forwarding so that
			// concurrent requests for the same cache object share one
			// origin fetch (Squid-style collapsed_forwarding).
			if opts.CollapsedRequest {
				// VaryProcessor selects a representation-specific ID before a
				// known-variant miss reaches this point. For a cold miss,
				// ObjectFlightGroup checks the origin's Vary fields before sharing
				// the response with requests carrying different headers.
				flightKey := objectFlightRequestKey(caching.id.HashStr(), req)
				flightResp, _, flightErr := objectFlight.DoRequest(flightKey, req.Header, opts.CollapsedRequestWaitTimeout.AsDuration(), func() (*http.Response, error) {
					r, e := caching.doProxy(req, false)
					if e != nil {
						return nil, e
					}
					return processor.postCacheProcessor(caching, req, r)
				})
				if flightErr != nil {
					return nil, flightErr
				}
				resp = flightResp
				return
			}

			// full MISS (collapsed forwarding disabled)
			resp, err = caching.doProxy(req, false)
			if err != nil {
				return nil, err
			}

			resp, err = processor.postCacheProcessor(caching, req, resp)
			return
		})

	}, middleware.EmptyCleanup, nil
}

// respondFromCache assembles a response from cached chunks for a cache HIT.
// It parses the Range header, builds a multi-part reader from disk, and
// runs post-cache processing (headers, cache status, store).
func (c *Caching) respondFromCache(req *http.Request) (*http.Response, error) {
	c.cacheStatus = storage.CacheHit

	rng, err := xhttp.SingleRange(req.Header.Get("Range"), c.md.Size)
	if err != nil {
		headers := make(http.Header)
		xhttp.CopyHeader(c.md.Headers, headers)
		headers.Set("Content-Range", fmt.Sprintf("bytes */%d", c.md.Size))
		return nil, xhttp.NewBizError(http.StatusRequestedRangeNotSatisfiable, headers)
	}

	c.markCacheStatus(rng.Start, rng.End)

	resp, err := c.lazilyRespond(req, rng.Start, rng.End)
	if err != nil {
		closeBody(resp)
		return nil, err
	}

	return c.processor.postCacheProcessor(c, req, resp)
}

func (c *Caching) lazilyRespond(req *http.Request, start, end int64) (*http.Response, error) {
	// 这里通过缓存的块大小来计算，而不是配置默认的 SliceSize
	// 这样已缓存的对象可以使用原来的配置块大小，不受配置文件变更影响
	psize := c.md.BlockSize
	// 计算请求的 start, end 块索引
	reqChunks := ioindexes.Build(uint64(start), uint64(end), psize)
	startOffset := start % int64(psize)

	hasRangeRequest := req.Header.Get("Range") != ""

	c.md.LastRefUnix = time.Now().Unix()

	c.log.Debugf("lazilyRespond %s %s start %d end %d", req.Method, c.id.Key(), start, end)

	// HEAD reqeust fast check and return.
	if req.Method == http.MethodHead {
		resp := buildNoBodyRespond(c, hasRangeRequest, start, end)
		return resp, nil
	}

	readers := make([]io.ReadCloser, 0, len(reqChunks))

	for i := 0; i < len(reqChunks); {
		reader, count, err := getContents(c, reqChunks, uint32(i))
		if err != nil {
			iobuf.AllCloser(readers).Close()
			return nil, err
		}

		if count == -1 {
			iobuf.AllCloser(readers).Close()
			readers = []io.ReadCloser{
				iobuf.RangeReader(reader, 0, int(c.md.Size-1), int(start), int(end)),
			}
			break
		}

		// head skip
		if i == 0 && startOffset > 0 {
			reader = iobuf.SkipReadCloser(reader, int64(startOffset))
		}

		// tail skip
		if i+count == len(reqChunks) {
			endLimit := uint64(count-1)*psize + uint64(end)%psize + 1
			if i == 0 {
				endLimit -= uint64(startOffset)
			}
			reader = iobuf.LimitReadCloser(reader, int64(endLimit))
		}

		readers = append(readers, reader)
		i += count
	}

	in := iobuf.PartsReadCloser(iobuf.AllCloser(readers), readers...)

	resp := buildNoBodyRespond(c, hasRangeRequest, start, end)
	resp.Body = in

	return resp, nil
}

func (c *Caching) getUpstreamReader(fromByte, toByte uint64, async bool) (io.ReadCloser, error) {
	if c.fills == nil {
		c.fills = &rangeFills{id: c.id}
	}
	sub := c.cloneForBackground()
	rawRange := sub.req.Header.Get("Range")

	// doSubRequest is parameterized by the union range so the flight group
	// can expand the range to cover multiple concurrent callers.
	doSubRequest := func(unionFrom, unionTo uint64) (*http.Response, error) {
		newRange := fmt.Sprintf("bytes=%d-%d", unionFrom, unionTo)
		// Vary selection still needs the original client headers on sub.req.
		subReq := sub.req.Clone(context.Background())
		subReq.Header.Set("Range", newRange)
		subReq.Header.Del(protocol.ProtocolCacheStatusKey)

		now := time.Now()
		sub.log.Debugf("getUpstreamReader doProxy[chunk]: begin: %s, rawRange: %s, newRange: %s", now, rawRange, newRange)
		resp, err := sub.doProxy(subReq, true)
		sub.log.Debugf("getUpstreamReader doProxy[chunk]: timeCost: %s, rawRange: %s, newRange: %s", time.Since(now), rawRange, newRange)
		if err != nil {
			closeBody(resp)
			return nil, err
		}
		// 206 Partial Content is expected for range requests.
		// If we get a different status code, it may indicate an issue with the upstream response.
		if resp.StatusCode != http.StatusPartialContent {
			sub.log.Warnf("getUpstreamReader doProxy[chunk]: status code: %d, bod size: %d", resp.StatusCode, resp.ContentLength)
			return resp, xhttp.NewBizError(resp.StatusCode, resp.Header)
		}
		return resp, nil
	}

	// Chunk-level collapsed forwarding: if another goroutine is already
	// fetching (possibly a different) byte range for this object, wait
	// and share the union response body (io.MultiWriter fan-out + RangeReader
	// trimming). This mirrors Squid's collapsed_forwarding at the chunk
	// level, with automatic range union.
	if c.chunkFlight != nil && c.opt.CollapsedRequest && c.id != nil {
		reader, _, err := c.chunkFlight.Do(c.id.HashStr(), fromByte, toByte,
			c.opt.CollapsedRequestWaitTimeout.AsDuration(), doSubRequest)
		// Both leader and shared callers are partial hits: at least one
		// chunk was missing and is being fetched from origin.

		// c.cacheStatus = storage.CachePartMiss
		// if shared {
		// 	c.cacheStatus = storage.CachePartHit
		// }
		return reader, err
	}

	// Any path that reaches getUpstreamReader is a partial hit: at least
	// one chunk was missing from cache and is now being fetched from
	// origin.  Set the status here for the async and sync paths (the
	// chunk-flight path above already sets it before returning).
	// c.cacheStatus = storage.CachePartMiss

	if async {
		return iobuf.AsyncReadCloser(func() (*http.Response, error) {
			return doSubRequest(fromByte, toByte)
		}), nil
	}

	resp, err := doSubRequest(fromByte, toByte)
	if resp != nil {
		return resp.Body, err
	}
	return nil, err
}

func (c *Caching) doProxy(req *http.Request, subRequest bool) (*http.Response, error) {
	proxyReq, err := c.processor.PreRequest(c, cloneRequest(req))
	if err != nil {
		return nil, fmt.Errorf("pre-request failed: %w", err)
	}

	c.log.Debugf("doProxy begin with %s", proxyReq.URL.String())

	resp, err := c.proxyClient.Do(proxyReq, c.opt.CollapsedRequest, c.opt.CollapsedRequestWaitTimeout.AsDuration())
	if err != nil {
		return resp, err
	}

	c.log.Debugf("doProxy upstream resp content-length %d content-range %s etag %q lm %q",
		resp.ContentLength, resp.Header.Get("Content-Range"),
		resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"))

	if log.Enabled(log.LevelDebug) {
		buf, _ := httputil.DumpResponse(resp, false)
		c.log.Debugf("doProxy resp dump: \n%s\n", string(buf))
	}

	// handle redirect caching
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusMovedPermanently {
		// origin response
		c.log.Debugf("doProxy upstream returns 301/302 url: %s location: %s",
			proxyReq.URL.String(), resp.Header.Get("Location"))
		return resp, nil
	}

	// handle Range Not Satisfiable
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		// errors.New("upstream returns 416 Range Not Satisfiable")
		return resp, xhttp.NewBizError(resp.StatusCode, resp.Header)
	}

	// Failed fills and background refreshes must not replace existing metadata.
	skipErrorCache := resp.StatusCode >= http.StatusBadRequest && resp.Header.Get(protocol.InternalCacheErrCode) != protocol.FlagOn
	if skipErrorCache && c.md != nil && !c.revalidate {
		return resp, fmt.Errorf("upstream returns error status: %d", resp.StatusCode)
	}

	// code check
	notModified := resp.StatusCode == http.StatusNotModified
	statusOK := resp.StatusCode == http.StatusOK
	partial := resp.StatusCode == http.StatusPartialContent

	if statusOK {
		// A full response is sized by Content-Length, even if the origin echoed a range.
		resp.Header.Del("Content-Range")
	}
	if partial && resp.Header.Get("Content-Range") == "" {
		closeBody(resp)
		return nil, xhttp.ErrContentRangeHeaderNotFound
	}
	respRange, err := xhttp.ParseContentRange(resp.Header)
	if !notModified && !statusOK && err != nil {
		c.log.Errorf("doProxy parse upstream Content-Range header failed: %v", err)
		closeBody(resp)
		return nil, err
	}

	hadBody := c.md != nil && !c.md.IsVary() && c.md.Chunks.Count() > 0
	unknownRangeSize := partial && respRange.ObjSize == 0
	c.noContentLen = err != nil || unknownRangeSize
	if !c.noContentLen && (statusOK || partial) {
		c.checkContentLength(respRange.ObjSize)
	}

	now := time.Now()
	if c.md == nil {
		c.md = &object.Metadata{
			ID:          c.id,
			Headers:     make(http.Header),
			BlockSize:   c.opt.SliceSize, // iobuf.BitBlock,
			Parts:       bitmap.Bitmap{},
			Size:        respRange.ObjSize,
			Code:        http.StatusOK,
			RespUnix:    now.Unix(),
			LastRefUnix: now.Unix(),
		}
	}

	// parsed cache-control header
	expiredAt, cacheable := xhttp.ParseCacheTime(protocol.ProtocolCacheTime, resp.Header)

	// expire time
	c.md.ExpiresAt = now.Add(expiredAt).Unix()
	c.md.RespUnix = now.Unix()
	c.md.LastRefUnix = now.Unix()
	c.cacheable = cacheable && !unknownRangeSize

	// file changed.
	if !notModified {

		xhttp.RemoveHopByHopHeaders(resp.Header)

		statusCode := resp.StatusCode
		if partial {
			statusCode = http.StatusOK
		}
		c.md.Code = statusCode
		if !c.noContentLen {
			c.md.Size = respRange.ObjSize
		}

		if skipErrorCache {
			c.cacheable = false
			c.md.Headers = resp.Header.Clone()
		}

		// `cacheable` means can write to cache storage
		if c.cacheable {
			// flushbuffer 文件从这里写出到 bucket / disk
			flushBuffer, cleanup := c.flushbufferSlice(respRange)

			// save body stream to bucket(disk).
			resp.Body = iobuf.SavepartAsyncReaderWithWait(resp.Body, c.md.BlockSize, uint(respRange.Start), flushBuffer, c.flushFailed, cleanup, 8, cacheFillBlock.WithLabelValues(c.bucket.ID()).Observe)
		}

	}

	revalidating := c.revalidate
	resp, err = c.processor.PostRequest(c, proxyReq, resp)
	if revalidating && notModified && errors.Is(err, errIncompleteReplica) {
		// A 304 cannot repair a lost replica. Retry without conditional headers.
		c.cacheStatus = storage.CacheMiss
		return c.doProxy(req, false)
	}
	if err != nil {
		return resp, err
	}

	// upgrade to chunked type
	if c.noContentLen && statusOK {
		c.md.Flags |= object.FlagChunkedCache
	}

	// update indexdb headers
	if c.fileChanged || !subRequest {
		if _, staged := c.bucket.(storage.StagedFill); staged && (statusOK || partial) {
			// A new representation must never inherit validators or a chunk bitmap.
			c.md.Chunks.Clear()
			c.md.Headers = make(http.Header)
			if !c.cacheable && hadBody {
				_ = c.bucket.Discard(c.ctx, c.id)
			}
		}
		xhttp.CopyHeader(c.md.Headers, resp.Header)
	}

	// drop internal header
	c.md.Headers.Del("X-Protocol")
	c.md.Headers.Del("X-Protocol-Cache")
	c.md.Headers.Del("X-Protocol-Request-Id")

	c.log.Debugf("doProxy end %s %q code: %d %s", proxyReq.Method, proxyReq.URL.String(), resp.StatusCode, respRange.String())
	return resp, nil
}

func (c *Caching) flushbufferSlice(respRange xhttp.ContentRange) (iobuf.EventSuccess, iobuf.EventClose) {
	// is chunked encoding
	// chunked encoding when object size unknown, waiting for Read io.EOF
	chunked := respRange.ObjSize <= 0

	// auto calculate end part with block-size.
	endPart := func() uint32 {
		epart := uint32(respRange.ObjSize / c.md.BlockSize)
		if respRange.ObjSize%c.md.BlockSize > 0 {
			epart++
		}
		return epart
	}()

	// Merge before the completion check and serialize index writes from sibling fills.
	staged, isStaged := c.bucket.(storage.StagedFill)
	async := c.opt.AsyncFlushChunk || isStaged
	updateChunks := func(store bool) error {
		if f := c.fills; f != nil && f.id == c.id && !c.fileChanged {
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.chunks) > 0 {
				c.md.Chunks.Or(f.chunks)
			}
			f.chunks = c.md.Chunks.Clone(&f.chunks)
		}
		if store {
			return c.bucket.Store(c.req.Context(), c.md)
		}
		return nil
	}

	failed := false
	writerBuffer := func(buf []byte, index uint32, current uint64, eof bool) (err error) {
		if !c.cacheable || failed {
			return nil
		}
		if chunked {
			c.md.Size = current
			c.md.Headers.Set("Content-Length", fmt.Sprintf("%d", current))
		} else if uint64(len(buf)) != c.md.BlockSize && current != respRange.ObjSize {
			return nil
		}
		defer func() {
			if err == nil {
				return
			}
			if errors.Is(err, os.ErrClosed) && !isStaged {
				err = nil
				return
			}
			cacheChunkWriteTotal.WithLabelValues("failed", c.bucket.StoreType()).Inc()
			if isStaged {
				// A local cache failure must not truncate the upstream response.
				failed = true
				c.flushFailed(err)
				err = nil
			}
		}()
		f, wpath, err := c.bucket.WriteChunkFile(c.req.Context(), c.id, index)
		if err != nil {
			return err
		}
		n, writeErr := f.Write(buf)
		if n != len(buf) && writeErr == nil {
			writeErr = io.ErrShortWrite
		}
		if err = errors.Join(writeErr, f.Close()); err != nil {
			return err
		}
		c.md.Chunks.Set(index)
		if !async || eof {
			if err = updateChunks(!async); err != nil {
				return err
			}
		}
		// push verifier
		if eof && endPart == uint32(c.md.Chunks.Count()) && c.bucket.Type() != storage.TypeInMemory {
			c.log.Debug("file all chunk complete")

			key := c.id.HashStr()
			if isStaged {
				key, _, _ = strings.Cut(filepath.Base(wpath), "-")
			}
			c.opt.publish(context.Background(), &cacheCompleted{
				ratio:         0, // 0 = use verifier plugin ratio, 0 > = percent sampling, -1 = disable
				storeUrl:      c.id.Key(),
				storeKey:      key,
				storePath:     filepath.Dir(wpath),
				lastModified:  c.md.Headers.Get("Last-Modified"),
				contentLength: int64(c.md.Size),
				chunkCount:    c.md.Chunks.Count(),
				chunkSize:     c.md.BlockSize,
			})
		}
		cacheChunkWriteTotal.WithLabelValues("success", c.bucket.StoreType()).Inc()
		return nil
	}

	writerCloser := func(eof bool) {
		if !c.cacheable || failed {
			return
		}

		if isStaged && !eof {
			staged.AbortFill()
			return
		}
		if !eof && chunked {
			_ = c.bucket.DiscardWithMessage(c.req.Context(), c.id, "incomplete chunked file discard")
			return
		}

		if async {
			if err := updateChunks(true); err != nil {
				c.flushFailed(err)
			}
		}

	}

	return writerBuffer, writerCloser
}

// flushFailed flush cache file to bucket failed callback
func (c *Caching) flushFailed(err error) {
	c.log.Errorf("flush body to disk failed: %v", err)
	cacheFlushFailedTotal.WithLabelValues(c.bucket.StoreType()).Inc()
	if staged, ok := c.bucket.(storage.StagedFill); ok {
		staged.AbortFill()
		return
	}
	_ = c.bucket.DiscardWithMetadata(c.req.Context(), c.md)
}
