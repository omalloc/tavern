package disk_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/bucket/disk"
	_ "github.com/omalloc/tavern/storage/indexdb/pebble"
	"github.com/omalloc/tavern/storage/sharedkv"
)

func testBucketConfig(t testing.TB, tier string) *storagev1.BucketConfig {
	t.Helper()
	dir := t.TempDir()
	return &storagev1.BucketConfig{
		Path:   dir,
		Driver: "native",
		Type:   tier,
		DBType: "pebble",
		DBPath: filepath.Join(dir, ".indexdb"),
	}
}

func newTestBucket(t *testing.T, kv storagev1.SharedKV) storagev1.Bucket {
	t.Helper()
	bucket, err := disk.New(testBucketConfig(t, storagev1.TypeWarm), kv)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bucket.Close()) })
	return bucket
}

func writeChunk(t *testing.T, b storagev1.Bucket, id *object.ID, index uint32, data string) string {
	t.Helper()
	w, path, err := b.WriteChunkFile(t.Context(), id, index)
	require.NoError(t, err)
	n, err := io.WriteString(w, data)
	require.NoError(t, w.Close())
	require.NoError(t, err)
	require.Equal(t, len(data), n)
	return path
}

func TestMissKey(t *testing.T) {
	bucket := newTestBucket(t, sharedkv.NewEmpty())

	cackeKey := object.NewID("http://www.example.com/path/to/1M.bin")

	t.Logf("cache-key=%s", cackeKey.HashStr())

	md, err := bucket.Lookup(context.Background(), cackeKey)

	assert.ErrorIs(t, err, storagev1.ErrKeyNotFound)

	assert.Nil(t, md)
}

func TestCloseWaitsForChunk(t *testing.T) {
	bucket := newTestBucket(t, sharedkv.NewEmpty())
	id := object.NewID("http://example.com/file")
	w, path, err := bucket.WriteChunkFile(t.Context(), id, 0)
	require.NoError(t, err)
	defer w.Close()
	_, err = w.Write([]byte("complete"))
	require.NoError(t, err)

	closed := make(chan error, 1)
	go func() { closed <- bucket.Close() }()
	require.Eventually(t, func() bool {
		next, _, err := bucket.WriteChunkFile(t.Context(), id, 1)
		if next != nil {
			_ = next.Close()
		}
		return err == os.ErrClosed
	}, time.Second, time.Millisecond)
	select {
	case <-closed:
		t.Fatal("index closed before the pending chunk finished")
	default:
	}
	require.NoError(t, w.Close())
	require.NoError(t, <-closed)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "complete", string(data))
}

func TestHitKey(t *testing.T) {
	bucket := newTestBucket(t, sharedkv.NewEmpty())

	cackeKey := object.NewID("http://www.example.com/path/to/1M.bin")

	t.Logf("cache-key=%s", cackeKey.HashStr())

	err := bucket.Store(context.Background(), &object.Metadata{
		Flags:       object.FlagCache,
		ID:          cackeKey,
		Code:        http.StatusOK,
		Size:        1,
		RespUnix:    time.Now().Unix(),
		LastRefUnix: time.Now().Unix(),
		Refs:        1,
		ExpiresAt:   time.Now().Add(time.Second * 30).Unix(),
		Headers:     make(http.Header),
	})

	assert.NoError(t, err)

	md, err := bucket.Lookup(context.Background(), cackeKey)

	assert.NoError(t, err)
	assert.NotNil(t, md)

	t.Logf("flags=%d size=%d, code=%d, refs=%d", md.Flags, md.Size, md.Code, md.Refs)

	assert.Equal(t, md.Flags, object.FlagCache)
	assert.Equal(t, md.Size, uint64(1))
	assert.Equal(t, md.Code, http.StatusOK)

	t.Logf("filepath=%s", cackeKey.WPath("/"))
}

func TestStorePreservesSharedHeaders(t *testing.T) {
	bucket := newTestBucket(t, sharedkv.NewEmpty())

	want := http.Header{"Etag": {`"v1"`}, "Vary": {"Origin", "Accept-Encoding"}}
	md := &object.Metadata{ID: object.NewID("http://example.com/file"), Headers: want.Clone()}
	md.Headers.Set("X-Protocol", "https")
	md.Headers.Set("X-Protocol-Cache", "MISS")
	md.Headers.Set("X-Protocol-Request-ID", "req-1")
	original := md.Headers.Clone()

	read := make(chan string, 1)
	go func() { read <- md.Headers.Get("X-Protocol") }()
	err := bucket.Store(t.Context(), md)
	assert.Equal(t, "https", <-read)
	require.NoError(t, err)
	assert.Equal(t, original, md.Headers)

	stored, err := bucket.Lookup(t.Context(), md.ID)
	require.NoError(t, err)
	assert.Equal(t, want, stored.Headers)
}

func TestStoreCountsObjectsPerDomain(t *testing.T) {
	ctx := t.Context()
	kv := sharedkv.NewMemSharedKV()
	t.Cleanup(func() { require.NoError(t, kv.Close()) })
	b := newTestBucket(t, kv)
	check := func(want int) {
		t.Helper()
		n, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
		require.NoError(t, err)
		require.EqualValues(t, want, b.Objects())
		assert.EqualValues(t, want, n)
	}

	id := object.NewID("https://example.org/file")
	for i := range uint32(2) {
		writeChunk(t, b, id, i, "data")
		md := &object.Metadata{ID: id, Size: 8, BlockSize: 4}
		md.Chunks.Set(i)
		require.NoError(t, b.Store(ctx, md))
		check(1)
	}
	md, err := b.Lookup(ctx, id)
	require.NoError(t, err)
	require.True(t, md.HasComplete())
	md.ExpiresAt = 1
	require.NoError(t, b.Store(ctx, md))
	check(1)

	other := object.NewID("https://example.org/other")
	require.NoError(t, b.Store(ctx, &object.Metadata{ID: other}))
	check(2)
	require.NoError(t, b.Remove(ctx, other))
	require.NoError(t, b.Remove(ctx, other))
	check(1)
	require.NoError(t, b.Discard(ctx, id))
	check(0)
}

func TestConcurrentDomainCounts(t *testing.T) {
	ctx := t.Context()
	kv := sharedkv.NewMemSharedKV()
	t.Cleanup(func() { require.NoError(t, kv.Close()) })
	buckets := []storagev1.Bucket{newTestBucket(t, kv), newTestBucket(t, kv)}
	const objects = 32
	var wg sync.WaitGroup
	check := func(want int) {
		t.Helper()
		wg.Wait()
		n, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
		require.NoError(t, err)
		assert.EqualValues(t, want, buckets[0].Objects()+buckets[1].Objects())
		assert.EqualValues(t, want, n)
	}
	// Race two fills of each key and share the host counter across buckets.
	for i := range objects {
		b := buckets[i%len(buckets)]
		id := object.NewID(fmt.Sprintf("https://example.org/%d", i))
		for index := range uint32(2) {
			wg.Go(func() {
				md := &object.Metadata{ID: id, Size: 8, BlockSize: 4}
				md.Chunks.Set(index)
				assert.NoError(t, b.Store(ctx, md))
			})
		}
	}
	check(objects)
	for i := range objects {
		b := buckets[i%len(buckets)]
		id := object.NewID(fmt.Sprintf("https://example.org/%d", i))
		md, err := b.Lookup(ctx, id)
		require.NoError(t, err)
		require.True(t, md.HasComplete())
		wg.Go(func() { assert.NoError(t, b.Discard(ctx, id)) })
	}
	check(0)
}

func TestConcurrentHotChunkMerge(t *testing.T) {
	ctx := t.Context()
	kv := sharedkv.NewMemSharedKV()
	t.Cleanup(func() { require.NoError(t, kv.Close()) })
	b := newTestBucket(t, kv)
	id := object.NewID("https://example.org/hot")
	const chunks = 130
	var wg sync.WaitGroup
	for i := range uint32(chunks) {
		wg.Go(func() {
			md := &object.Metadata{ID: id, Size: chunks, BlockSize: 1}
			md.Chunks.Set(i)
			assert.NoError(t, b.Store(ctx, md))
		})
	}
	wg.Wait()

	// Filtering the headers must preserve the merged bitmap even when it grows.
	refresh := &object.Metadata{ID: id, Size: chunks, BlockSize: 1,
		Headers: http.Header{"X-Protocol": {"https"}, "Etag": {"updated"}}}
	refresh.Chunks.Set(0)
	require.NoError(t, b.Store(ctx, refresh))
	require.Equal(t, chunks, refresh.Chunks.Count())
	stored, err := b.Lookup(ctx, id)
	require.NoError(t, err)
	require.Equal(t, refresh.Chunks, stored.Chunks)
	require.Equal(t, http.Header{"Etag": {"updated"}}, stored.Headers)
	require.Equal(t, "https", refresh.Headers.Get("X-Protocol"))
	count, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.EqualValues(t, 1, count)

	require.NoError(t, b.Discard(ctx, id))
	next := &object.Metadata{ID: id, Size: chunks, BlockSize: 1}
	next.Chunks.Set(5)
	require.NoError(t, b.Store(ctx, next))
	require.Equal(t, 1, next.Chunks.Count())
	count, err = kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
}

func TestConcurrentStoreRemove(t *testing.T) {
	ctx := t.Context()
	kv := sharedkv.NewMemSharedKV()
	t.Cleanup(func() { require.NoError(t, kv.Close()) })
	b := newTestBucket(t, kv)
	id := object.NewID("https://example.org/hot")
	var wg sync.WaitGroup
	for i := range uint32(64) {
		wg.Go(func() {
			md := &object.Metadata{ID: id}
			md.Chunks.Set(i)
			assert.NoError(t, b.Store(ctx, md))
			assert.NoError(t, b.Remove(ctx, id))
		})
	}
	wg.Wait()
	require.Zero(t, b.Objects())
	count, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.Zero(t, count)
	_, err = kv.Get(ctx, []byte("ix/"+b.ID()+"/"+id.Key()))
	require.ErrorIs(t, err, storagev1.ErrKeyNotFound)
}

func TestChunkCommitFailures(t *testing.T) {
	ctx := t.Context()
	b := newTestBucket(t, sharedkv.NewEmpty())
	id := object.NewID("https://example.org/file")

	// Block the final rename with a directory, then block creation of the temp file.
	w, path, err := b.WriteChunkFile(ctx, id, 0)
	require.NoError(t, err)
	defer w.Close()
	require.NoError(t, os.Mkdir(path, 0o755))
	require.Error(t, w.Close())
	tmp, err := filepath.Glob(path + ".tmp*")
	require.NoError(t, err)
	require.Empty(t, tmp)
	require.NoError(t, os.Remove(path))
	dir := filepath.Dir(path)
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.WriteFile(dir, nil, 0o600))
	_, _, err = b.WriteChunkFile(ctx, id, 1)
	require.Error(t, err)

	require.NoError(t, b.Close())
	require.ErrorIs(t, b.Store(ctx, &object.Metadata{ID: id}), os.ErrClosed)
	require.ErrorIs(t, b.Remove(ctx, id), os.ErrClosed)
}
