package caching

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/kelindar/bitmap"
	"github.com/omalloc/proxy/selector"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/pkg/iobuf"
	"github.com/omalloc/tavern/pkg/traces"
	xhttp "github.com/omalloc/tavern/pkg/x/http"
	"github.com/omalloc/tavern/proxy"
)

var cachingPool = sync.Pool{
	New: func() any {
		return &Caching{}
	},
}

type Caching struct {
	log          *log.Helper
	processor    *ProcessorChain
	opt          *cachingOption
	req          *http.Request
	ctx          context.Context
	rootID       *object.ID
	id           *object.ID
	md           *object.Metadata
	rootmd       *object.Metadata
	bucket       storage.Bucket
	observer     storage.AccessObserver
	proxyClient  proxy.Proxy
	chunkFlight  *ChunkFlightGroup
	fills        *rangeFills
	cacheStatus  storage.CacheStatus
	cacheable    bool
	hit          bool
	prefetch     bool
	revalidate   bool
	fileChanged  bool
	noContentLen bool // noContentLen indicates whether the content length is omitted in the HTTP response.
	migration    bool // cache migration
}

// Range fills share only the completed chunks for this response.
type rangeFills struct {
	mu     sync.Mutex
	id     *object.ID
	chunks bitmap.Bitmap
}

// Snapshot mutable request state before handing it to a background goroutine.
func (c *Caching) cloneForBackground() *Caching {
	clone := *c
	clone.req = c.req.Clone(c.req.Context())
	clone.md = c.md.Clone()
	if staged, ok := c.bucket.(storage.StagedFill); ok {
		clone.bucket = staged.ForkFill()
	}
	if c.rootmd != nil {
		clone.rootmd = c.rootmd.Clone()
	}
	return &clone
}

func (c *Caching) markCacheStatus(start, end int64) {
	if c.req.Method == http.MethodHead || end == math.MaxInt {
		if c.migration {
			c.cacheStatus = storage.CacheHotHit
		}
		return
	}

	psize := int64(c.md.BlockSize)

	first := uint32(start / psize)
	last := uint32(end / psize)

	// full hit
	if iobuf.FullHit(first, last, c.md.Chunks) {
		c.cacheStatus = storage.CacheHit
		if c.migration {
			c.cacheStatus = storage.CacheHotHit
		}
		return
	}

	// part hit
	if iobuf.PartHit(first, last, c.md.Chunks) {
		c.cacheStatus = storage.CachePartHit
		return
	}

	// part miss
	c.cacheStatus = storage.CachePartMiss
}

func (c *Caching) setXCache(resp *http.Response) {
	if resp == nil {
		return
	}

	resp.Header.Set(protocol.ProtocolCacheStatusKey, strings.Join([]string{c.cacheStatus.String(), "from", c.opt.Hostname, c.bucket.StoreType(), "(tavern/4.0)"}, " "))

	tr := traces.FromContext(c.req.Context())
	tr.CacheStatus = c.cacheStatus.String()

	// debug header
	if trace := c.req.Header.Get(protocol.InternalTraceKey); trace != "" {
		resp.Header.Set(protocol.InternalStoreUrl, c.id.Key())
		resp.Header.Set(protocol.InternalSwapfile, c.id.WPath(c.bucket.Path()))
	}
}

func (c *Caching) hasNoCache() bool {
	return c.md == nil
}

func (c *Caching) reset() {
	c.rootID = nil
	c.id = nil
	c.md = nil
	c.rootmd = nil
	c.fills = nil
	c.cacheable = false
	c.hit = false
	c.prefetch = false
	c.revalidate = false
	c.fileChanged = false
	c.noContentLen = false
	c.migration = false
}

func (c *Caching) getAvailableChunks() (available []uint32) {
	available = make([]uint32, 0, c.md.Chunks.Count())
	c.md.Chunks.Range(func(x uint32) {
		available = append(available, x)
	})
	return available
}

func buildNoBodyRespond(c *Caching, hasRangeRequest bool, start, end int64) *http.Response {
	resp := &http.Response{
		// 状态码可以统一在这里固定 200，由 PostRequest 阶段或 postCacheProcessor 统一处理
		StatusCode:    c.md.Code, // http.StatusOK,
		ContentLength: int64(c.md.Size),
		Header:        make(http.Header),
	}

	xhttp.CopyHeader(resp.Header, c.md.Headers)

	for k := range keyMap {
		resp.Header.Del(k)
	}

	// 206 Range 头处理
	if hasRangeRequest {
		resp.StatusCode = http.StatusPartialContent
		resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, c.md.Size))
	}

	// 计算真实 CL, 这里主要防止出现 0 body size 的情况
	cl := end - start + 1
	resp.ContentLength = cl
	resp.Header.Set("Content-Length", strconv.FormatInt(cl, 10))

	return resp
}

var errIncompleteReplica = errors.New("writeback: requested range is not fully cached")

// getContents retrieves content based on the requested chunks, starting from the specified position.
// It returns an io.ReadCloser for the content, the number of chunks processed, and an error if any.
func getContents(c *Caching, reqChunks []uint32, from uint32) (io.ReadCloser, int, error) {
	idx := reqChunks[from]
	partSize := c.opt.SliceSize
	if c.md.BlockSize > 0 {
		partSize = uint64(c.md.BlockSize)
	}

	// find the first existing chunk
	f, err1 := getSliceChunkFile(c, idx)
	if _, staged := c.bucket.(storage.StagedFill); staged && (err1 != nil || f == nil) {
		// Fetch the requested interval in one response before sending any bytes.
		return nil, 0, errIncompleteReplica
	}
	if err1 != nil {
		return nil, 0, err1
	}

	if f != nil {
		// check file size
		if err := checkChunkSize(c, f, idx); err == nil {
			return f, 1, nil
		}
		_ = f.Close()
	}

	// get all hit block
	availableChunks := c.getAvailableChunks()
	slices.SortFunc(availableChunks, func(i, j uint32) int {
		return int(i - j)
	})
	// find last hit block index
	index := sort.Search(len(availableChunks), func(i int) bool {
		return availableChunks[i] > reqChunks[from] &&
			availableChunks[i] <= reqChunks[len(reqChunks)-1] // last request chunk index
	})

	c.log.Debugf("find available chunk index %d, availableChunks: %v", index, availableChunks)
	fromByte := uint64(reqChunks[from] * uint32(c.md.BlockSize))
	if index < len(availableChunks) {
		chunkFile, _ := getSliceChunkFile(c, availableChunks[index])
		if chunkFile != nil {
			if err := checkChunkSize(c, chunkFile, availableChunks[index]); err != nil {
				_ = chunkFile.Close()
				_ = c.bucket.Discard(context.Background(), c.id)
				return nil, 0, err
			}

			// Identify an anchor block and synchronize any missing blocks prior to the current index.
			toByte := min(c.md.Size-1, uint64(availableChunks[index]*uint32(partSize))-1)

			// Request is automatically cloned by getUpstreamReader
			cacheFillrangeTotal.WithLabelValues(c.bucket.StoreType()).Inc()
			reader, err := c.getUpstreamReader(fromByte, toByte, true)
			if err != nil {
				_ = chunkFile.Close()
				return nil, 0, err
			}

			return iobuf.PartsReadCloser(iobuf.NopCloser(), reader, chunkFile), int(availableChunks[index]-reqChunks[from]) + 1, nil
		}
	}

	// no more hit block, fill
	rawRange := c.req.Header.Get("Range")
	rng, _ := xhttp.SingleRange(rawRange, c.md.Size)
	tailChunkSize := uint64(reqChunks[len(reqChunks)-1]+1)*uint64(partSize) - 1
	if rng != nil && tailChunkSize > uint64(rng.End) {
		tailChunkSize = uint64(rng.End)
	}
	toByte := min(c.md.Size-1, tailChunkSize)

	// Request is automatically cloned by getUpstreamReader
	cacheFillrangeTotal.WithLabelValues(c.bucket.StoreType()).Inc()
	reader, err := c.getUpstreamReader(fromByte, toByte, true)
	if err != nil {
		return nil, 0, err
	}

	return reader, len(reqChunks) - int(from), nil
}

func getSliceChunkFile(c *Caching, from uint32) (storage.File, error) {
	f, wpath, err := c.bucket.ReadChunkFile(c.req.Context(), c.id, from)
	c.log.Debugf("loading chunk slice from path: %s buf-range: %d-%d", wpath, from*uint32(c.md.BlockSize), (from+1)*uint32(c.md.BlockSize)-1)
	if err == nil {
		return f, nil
	}

	if !os.IsNotExist(err) {
		if isTooManyFiles(err) {
			return nil, err
		}
		c.log.Errorf("unexpected error while trying to load %s from storage: %s", from, err)
		return nil, err
	}

	c.log.Debugf("load chunk slice from path: %s failed err %s", wpath, err)
	return nil, nil
}

func checkChunkSize(c *Caching, f storage.File, idx uint32) error {
	stat, err := f.Stat()
	if err != nil {
		c.log.Errorf("failed to stat chunk file %s: %s", f.Name(), err)
		return err
	}

	size := stat.Size()

	realSize := c.opt.SliceSize
	if c.md.BlockSize > 0 {
		realSize = c.md.BlockSize
	}

	if idx == uint32(c.md.Size/realSize) {
		realSize = c.md.Size % realSize // last chunk size
	}

	if size != int64(realSize) {
		c.log.Errorf("chunk file %s size mismatch: expected %d, got %d", f.Name(), realSize, size)
		return fmt.Errorf("file-size(%d) != chunk-size(%d); fileName: %s", size, realSize, f.Name())
	}

	return nil
}

// isTooManyFiles checks if the provided error is due to too many open files.
func isTooManyFiles(err error) bool {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		return errors.Is(pathError.Err, syscall.EMFILE)
	}
	return errors.Is(err, syscall.EMFILE)
}

func cloneRequest(req *http.Request) *http.Request {
	proxyURL, _ := url.Parse(req.URL.String())
	if proxyURL.Host == "" {
		proxyURL.Host = req.Host
	}
	if proxyURL.Scheme == "" {
		proxyURL.Scheme = xhttp.Scheme(req)
	}
	proxyReq := &http.Request{
		ProtoMajor: req.ProtoMajor,
		ProtoMinor: req.ProtoMinor,
		Proto:      req.Proto,
		Host:       req.Host,
		Method:     req.Method,
		URL:        proxyURL,
		Header:     make(http.Header),
	}
	xhttp.CopyHeader(proxyReq.Header, req.Header)
	xhttp.RemoveHopByHopHeaders(proxyReq.Header)

	// custom upstream addr
	if upsAddr := req.Header.Get(protocol.InternalUpstreamAddr); upsAddr != "" {
		proxyReq = proxyReq.WithContext(
			selector.NewPeerContext(context.Background(), selector.NewPeer(selector.NewNode("http", upsAddr, map[string]string{}))),
		)
	}

	return proxyReq
}

func newObjectIDFromRequest(req *http.Request, vd string, includeQuery bool) (*object.ID, error) {
	if storeURL := req.Header.Get(protocol.InternalStoreUrl); storeURL != "" {
		return object.NewVirtualID(storeURL, vd), nil
	}

	if includeQuery {
		return object.NewVirtualID(req.URL.String(), vd), nil
	}

	return object.NewVirtualID(fmt.Sprintf("%s://%s%s", req.URL.Scheme, req.Host, req.URL.Path), vd), nil
}

func closeBody(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}
