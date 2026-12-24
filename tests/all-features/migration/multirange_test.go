package migration_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omalloc/proxy/selector"
	"github.com/omalloc/proxy/selector/once"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/pkg/e2e"
	"github.com/omalloc/tavern/proxy"
	"github.com/omalloc/tavern/server"
	"github.com/omalloc/tavern/storage"
)

func TestMultiRangeDemotionPreservesChunks(t *testing.T) {
	// The shared E2E server has only a memory bucket. Run the same HTTP
	// pipeline with an isolated disk and room for exactly one hot object.
	data, err := os.ReadFile("../../config.test.yaml")
	require.NoError(t, err)
	var cfg conf.Bootstrap
	require.NoError(t, yaml.Unmarshal(data, &cfg))
	cfg.Server.AccessLog.Enabled = false
	block := int(cfg.Storage.SliceSize)
	const tail = 300 << 10
	file := e2e.GenFile(t, 4*block+tail)
	cfg.Storage.Buckets = []*conf.Bucket{
		{Path: t.TempDir(), Type: storagev1.TypeWarm},
		{Path: "inmemory", Driver: "memory", Type: storagev1.TypeHot, MaxObjectLimit: 1, MaxSizeBytes: uint64(file.Size)},
	}
	store, err := storage.NewMigrator(cfg.Storage, log.DefaultLogger)
	require.NoError(t, err)

	const host = "cache.example.com"
	const path = "/migration/multirange"
	var originCalls atomic.Int32
	origin := httptest.NewServer(e2e.RespCallbackFile(file, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		if r.URL.Path == path {
			originCalls.Add(1)
		}
	}))
	defer origin.Close()
	defer storage.SetDefault(storage.Current())
	defer proxy.SetDefault(proxy.GetProxy())
	storage.SetDefault(store)
	proxy.SetDefault(proxy.New(proxy.WithSelector(once.New()), proxy.WithInitialNodes([]selector.Node{
		selector.NewNode("http", origin.Listener.Addr().String(), nil),
	})))
	srv := server.NewServer(nil, &cfg, nil).(*server.HTTPServer)
	defer srv.Stop(context.Background())
	edge := httptest.NewServer(srv.Handler)
	defer edge.Close()
	edge.Client().Timeout = 10 * time.Second

	ctx := t.Context()
	get := func(path, rawRange string) ([]byte, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, edge.URL+path, nil)
		require.NoError(t, err)
		req.Host = host
		status := http.StatusOK
		if rawRange != "" {
			req.Header.Set("Range", rawRange)
			status = http.StatusPartialContent
		}
		resp, err := edge.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, status, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		cache, _, _ := strings.Cut(resp.Header.Get(protocol.ProtocolCacheStatusKey), " ")
		return body, cache
	}

	id := object.NewID("http://" + host + path)
	warm := store.SelectLayer(ctx, id, storagev1.TypeWarm)
	hot := store.SelectLayer(ctx, id, storagev1.TypeHot)
	promote := func(path string, index int) {
		t.Helper()
		key := object.NewID("http://" + host + path)
		start := index * block
		_, cache := get(path, fmt.Sprintf("bytes=%d-%d", start, min(start+block, file.Size)-1))
		require.Equal(t, "MISS", cache)
		require.Eventually(t, func() bool {
			_, err := os.Stat(key.WPathSlice(warm.Path(), uint32(index)))
			return err == nil && warm.Exist(ctx, key.Bytes())
		}, 3*time.Second, time.Millisecond)
		for range cfg.Storage.Migration.Promote.MinHits {
			get(path, fmt.Sprintf("bytes=%d-%d", start, start+31))
		}
		require.Eventually(t, func() bool {
			return hot.Exist(ctx, key.Bytes()) && !warm.Exist(ctx, key.Bytes())
		}, 3*time.Second, time.Millisecond)
	}

	// Promote only chunk 2. The two Range subrequests fill 0 and 4 from
	// independent snapshots, then a full GET fills the remaining gaps.
	promote(path, 2)
	before := originCalls.Load()
	get(path, fmt.Sprintf("bytes=0-15,%d-%d", 4*block, 4*block+221))
	require.Equal(t, before+2, originCalls.Load(), "expected both missing ranges to be fetched")
	require.Eventually(t, func() bool {
		md, err := hot.Lookup(ctx, id)
		return err == nil && md.Chunks.Contains(4)
	}, 3*time.Second, time.Millisecond)
	body, cache := get(path, "")
	require.Equal(t, "PART_HIT", cache)
	require.Equal(t, file.MD5, e2e.SumMD5(body))
	calls := originCalls.Load()
	require.Eventually(t, func() bool {
		md, err := hot.Lookup(ctx, id)
		return err == nil && md.Chunks.Contains(1) && md.Chunks.Contains(3)
	}, 3*time.Second, time.Millisecond)
	body, _ = get(path, "")
	require.Equal(t, file.MD5, e2e.SumMD5(body))
	require.Equal(t, calls, originCalls.Load(), "hot read had to refill from origin")

	// Evict the first object. Inspect the files before another request can
	// silently restore a missing chunk from the origin.
	promote("/migration/evict", 4)
	require.True(t, warm.Exist(ctx, id.Bytes()))
	require.False(t, hot.Exist(ctx, id.Bytes()))
	disk := make([]byte, 0, file.Size)
	for i := range 5 {
		part, err := os.ReadFile(id.WPathSlice(warm.Path(), uint32(i)))
		require.NoError(t, err, "missing chunk %d after demotion", i)
		require.Len(t, part, min(block, file.Size-i*block))
		disk = append(disk, part...)
	}
	require.Equal(t, file.MD5, e2e.SumMD5(disk))
	body, cache = get(path, "")
	require.Equal(t, "HIT", cache)
	require.Equal(t, file.MD5, e2e.SumMD5(body))
	require.Equal(t, calls, originCalls.Load(), "demoted object had to refill from origin")
}
