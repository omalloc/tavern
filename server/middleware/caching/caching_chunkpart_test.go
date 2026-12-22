package caching

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kelindar/bitmap"
	"github.com/omalloc/tavern/api/defined/v1/event"
	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/proxy"
	"github.com/omalloc/tavern/storage/bucket/memory"
	"github.com/omalloc/tavern/storage/sharedkv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rangeProxy struct {
	proxy.Proxy
	bodies sync.WaitGroup
}

type rangeBody struct {
	io.Reader
	done func()
}

func (b rangeBody) Close() error {
	b.done()
	return nil
}

func (p *rangeProxy) Do(req *http.Request, _ bool, _ time.Duration) (*http.Response, error) {
	p.bodies.Add(1)
	r := strings.TrimPrefix(req.Header.Get("Range"), "bytes=")
	return &http.Response{
		StatusCode: http.StatusPartialContent,
		Header:     http.Header{"Content-Range": {"bytes " + r + "/16"}},
		Body:       rangeBody{strings.NewReader("fill"), p.bodies.Done},
	}, nil
}

func TestConcurrentRangeFills(t *testing.T) {
	for _, asyncFlush := range []bool{true, false} {
		for _, collapsed := range []bool{true, false} {
			t.Run(fmt.Sprintf("async_flush_chunk=%t/collapsed=%t", asyncFlush, collapsed), func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.com/file", nil)
				require.NoError(t, err)
				c := newVaryTestCaching(t, req)
				c.processor = NewProcessorChain(NewFileChangedProcessor())
				origin := &rangeProxy{}
				c.proxyClient = origin
				c.chunkFlight = &ChunkFlightGroup{}
				c.opt.CollapsedRequest = collapsed
				c.opt.SliceSize, c.md.BlockSize = 4, 4
				c.opt.AsyncFlushChunk = asyncFlush
				c.cacheable = false
				c.md.Headers.Set("ETag", "original")
				var completed atomic.Int32
				c.opt.publish = func(context.Context, event.CacheCompleted) { completed.Add(1) }

				// Two gaps in one response start independent upstream readers.
				for _, index := range []uint32{1, 3} {
					f, _, err := c.bucket.WriteChunkFile(t.Context(), c.id, index)
					require.NoError(t, err)
					_, err = io.WriteString(f, "disk")
					require.NoError(t, err)
					require.NoError(t, f.Close())
					c.md.Chunks.Set(index)
				}

				resp, err := c.respondFromCache(req)
				require.NoError(t, err)
				// Exercise the same nested WriterTo path as the HTTP server.
				var body strings.Builder
				_, err = io.CopyBuffer(&body, resp.Body, nil)
				assert.NoError(t, resp.Body.Close())
				// A collapsed reader can reach its range end before the writer closes.
				origin.bodies.Wait()
				assert.Equal(t, "filldiskfilldisk", body.String())
				require.NoError(t, err)
				assert.Equal(t, "original", resp.Header.Get("ETag"))
				assert.False(t, c.cacheable)
				assert.Equal(t, []uint32{1, 3}, c.getAvailableChunks())
				stored, err := c.bucket.Lookup(t.Context(), c.id)
				require.NoError(t, err)
				assert.True(t, stored.HasComplete(), "stored chunks: %v", stored.Chunks)
				assert.EqualValues(t, 1, completed.Load())
			})
		}
	}
}

func mockProcessorChain() *ProcessorChain {
	return &ProcessorChain{}
}

func makebuf(size int) []byte {
	buf := make([]byte, size)
	_, _ = rand.Read(buf)
	return buf
}

func Test_getContents(t *testing.T) {
	memoryBucket, _ := memory.New(&storage.BucketConfig{}, sharedkv.NewEmpty())

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://www.example.com/path/to/1.apk", nil)
	objectID, _ := newObjectIDFromRequest(req, "", true)
	c := &Caching{
		log:       log.NewHelper(log.GetLogger()),
		processor: mockProcessorChain(),
		id:        objectID,
		req:       req,
		opt: &cachingOption{
			SliceSize: 524288,
		},
		md: &object.Metadata{
			ID:        objectID,
			BlockSize: 524288,
			Chunks:    bitmap.Bitmap{},
		},
		bucket:      memoryBucket,
		proxyClient: proxy.New(),
	}

	// 模拟已有的块：0, 2
	c.md.Chunks.Set(0)
	c.md.Chunks.Set(2)

	c.md.Chunks.Range(func(x uint32) {
		f, wpath, err := memoryBucket.WriteChunkFile(context.Background(), objectID, x)
		if err != nil {
			t.Fatal(err)
		}

		t.Logf("write chunk file %s", wpath)

		buf := makebuf(1 << 19)
		_, _ = f.Write(buf)
		_ = f.Close()
	})

	reqChunks := []uint32{1, 2}

	readers := make([]io.ReadCloser, 0, len(reqChunks))
	for i := 0; i < len(reqChunks); {
		reader, count, err := getContents(c, reqChunks, uint32(i))
		assert.NoError(t, err)

		if count == -1 {
			break
		}

		readers = append(readers, reader)
		i += count
	}

	t.Logf("all readers %d", len(readers))

	// 缓存 0，2
	// 请求 1，2
	// MISS chunk1, HIT chunk2
	// 因找到首个 chunk1 时，会找到最近的一个 HIT chunk,并拼接成一个流
	// 所以最终会返回一个流，包含 chunk1 和 chunk2 的数据
	assert.Equal(t, 1, len(readers))
}

// Test_getContents_lastChunkSizeMismatch verifies that checkChunkSize receives
// the correct chunk index (availableChunks[index]) rather than the requested
// chunk index (idx). When the available anchor chunk is the last chunk with a
// smaller size, passing the wrong index would cause a false size-mismatch error.
func Test_getContents_lastChunkSizeMismatch(t *testing.T) {
	memoryBucket, _ := memory.New(&storage.BucketConfig{}, sharedkv.NewEmpty())

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://www.example.com/path/to/2.apk", nil)
	req.Header.Set("Range", "bytes=524288-1672863")
	objectID, _ := newObjectIDFromRequest(req, "", true)

	blockSize := uint64(524288)
	totalSize := blockSize*3 + 100000 // 3 full chunks + 1 partial last chunk (100000 bytes)

	c := &Caching{
		log:       log.NewHelper(log.GetLogger()),
		processor: mockProcessorChain(),
		id:        objectID,
		req:       req,
		opt: &cachingOption{
			SliceSize: blockSize,
		},
		md: &object.Metadata{
			ID:        objectID,
			Size:      totalSize,
			BlockSize: blockSize,
			Chunks:    bitmap.Bitmap{},
		},
		bucket:      memoryBucket,
		proxyClient: proxy.New(),
	}

	// Cached chunks: 0 (full) and 3 (last, partial)
	c.md.Chunks.Set(0)
	c.md.Chunks.Set(3)

	// Write chunk 0 with full block size
	f0, _, err := memoryBucket.WriteChunkFile(context.Background(), objectID, 0)
	assert.NoError(t, err)
	_, _ = f0.Write(makebuf(int(blockSize)))
	_ = f0.Close()

	// Write chunk 3 (last chunk) with partial size
	f3, _, err := memoryBucket.WriteChunkFile(context.Background(), objectID, 3)
	assert.NoError(t, err)
	_, _ = f3.Write(makebuf(int(totalSize % blockSize))) // 100000 bytes
	_ = f3.Close()

	// Request chunks 1, 2, 3
	// idx will be reqChunks[0]=1, but the anchor chunk found is chunk 3 (the last chunk).
	// Before the fix, checkChunkSize was called with idx=1 instead of 3,
	// causing it to expect full blockSize (524288) for a 100000-byte file.
	reqChunks := []uint32{1, 2, 3}

	readers := make([]io.ReadCloser, 0, len(reqChunks))
	for i := 0; i < len(reqChunks); {
		reader, count, err := getContents(c, reqChunks, uint32(i))
		assert.NoError(t, err, "getContents should not return a size mismatch error")

		if count == -1 {
			break
		}

		readers = append(readers, reader)
		i += count
	}

	t.Logf("all readers %d", len(readers))
	assert.Equal(t, 1, len(readers))
}
