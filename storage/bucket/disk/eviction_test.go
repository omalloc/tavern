package disk

import (
	"context"
	"fmt"
	"io"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/pkg/algorithm/lru"
	"github.com/omalloc/tavern/storage/sharedkv"
)

type evictionIndex struct {
	storage.IndexDB
	entries   map[string]*object.Metadata
	getErr    error
	setErr    error
	deleteErr error
}

func (db *evictionIndex) Close() error { return nil }

func (db *evictionIndex) Get(_ context.Context, key []byte) (*object.Metadata, error) {
	if err := db.getErr; err != nil {
		db.getErr = nil
		return nil, err
	}
	md, ok := db.entries[string(key)]
	if !ok {
		return nil, storage.ErrKeyNotFound
	}
	return md, nil
}

func (db *evictionIndex) Delete(_ context.Context, key []byte) error {
	if db.deleteErr != nil {
		return db.deleteErr
	}
	delete(db.entries, string(key))
	return nil
}

func (db *evictionIndex) Set(_ context.Context, key []byte, md *object.Metadata) error {
	if db.setErr != nil {
		return db.setErr
	}
	db.entries[string(key)] = md.Clone()
	return nil
}

func evictionFixture(t *testing.T, n, limit int) (*diskBucket, *evictionIndex) {
	db := &evictionIndex{entries: make(map[string]*object.Metadata)}
	d := &diskBucket{
		opt:        &storage.BucketConfig{MaxObjectLimit: limit},
		path:       t.TempDir(),
		fileMode:   0o755,
		indexdb:    db,
		sharedkv:   sharedkv.NewEmpty(),
		cache:      lru.New[object.IDHash, storage.Mark](0),
		checkLimit: make(chan struct{}, 1),
		stop:       make(chan struct{}),
	}
	for i := range n {
		id := object.NewID(fmt.Sprintf("http://example.org/%d", i))
		md := &object.Metadata{ID: id}
		db.entries[string(id.Bytes())] = md
		d.track(md, false)
	}
	d.checkObjectLimit()
	return d, db
}

func TestDiskWatermarks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, db := evictionFixture(t, 70, 100)
		defer close(d.stop)
		id := object.NewID("http://example.org/0")
		w, path, err := d.WriteChunkFile(t.Context(), id, 0)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		db.entries[string(id.Bytes())].Chunks.Set(0)
		type reading struct {
			used float64
			err  error
		}
		samples := make(chan reading, 1)
		samples <- reading{used: 84}
		d.startEviction(func(string) (float64, error) {
			v := <-samples
			return v.used, v.err
		})
		samples <- reading{used: 84.9}
		time.Sleep(checkInterval)
		synctest.Wait()
		require.Len(t, db.entries, 70)
		samples <- reading{used: 85}
		time.Sleep(checkInterval)
		synctest.Wait()
		require.Len(t, db.entries, 38)
		require.False(t, AcceptReplica(d))
		require.NoFileExists(t, path)
		samples <- reading{used: 82}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Len(t, db.entries, 6)
		samples <- reading{used: 80}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Len(t, db.entries, 6)
		require.True(t, AcceptReplica(d))
		samples <- reading{used: 95}
		time.Sleep(checkInterval)
		synctest.Wait()
		require.Empty(t, db.entries)
		_, _, err = d.WriteChunkFile(t.Context(), id, 1)
		require.ErrorIs(t, err, os.ErrClosed)
		samples <- reading{err: os.ErrPermission}
		time.Sleep(checkInterval)
		synctest.Wait()
		require.True(t, d.paused.Load())
		samples <- reading{used: 94}
		time.Sleep(checkInterval)
		synctest.Wait()
		w, _, err = d.WriteChunkFile(t.Context(), id, 1)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	})
}

func TestObjectLimitDrainsBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, db := evictionFixture(t, 240, 10)
		defer close(d.stop)
		d.startEviction(func(string) (float64, error) { return 20, nil })
		synctest.Wait()
		require.Len(t, db.entries, 10)
		require.Equal(t, uint64(10), d.Objects())
	})
}

type retryIndexKV struct {
	storage.SharedKV
	writes int
}

func (kv *retryIndexKV) Set(context.Context, []byte, []byte) error {
	kv.writes++
	if kv.writes == 1 {
		return io.ErrShortWrite
	}
	return nil
}

func TestStoreRetriesReverseIndex(t *testing.T) {
	d, _ := evictionFixture(t, 0, 10)
	kv := &retryIndexKV{SharedKV: d.sharedkv}
	d.sharedkv = kv
	id := object.NewID("https://example.org/retry")
	for i := range uint32(3) {
		md := &object.Metadata{ID: id}
		md.Chunks.Set(i)
		require.NoError(t, d.Store(t.Context(), md))
		require.Equal(t, int(i)+1, md.Chunks.Count())
	}
	require.Equal(t, 2, kv.writes)
}

func TestStoreMergesOnlyCommittedChunks(t *testing.T) {
	d, db := evictionFixture(t, 0, 10)
	ctx := t.Context()
	id := object.NewID("https://example.org/hot")
	first := &object.Metadata{ID: id}
	first.Chunks.Set(1)
	require.NoError(t, d.Store(ctx, first))
	first.Chunks.Set(2) // The caller can reuse its bitmap after Store.
	db.setErr = io.ErrShortWrite
	failed := &object.Metadata{ID: id}
	failed.Chunks.Set(3)
	require.ErrorIs(t, d.Store(ctx, failed), io.ErrShortWrite)
	db.setErr = nil
	next := &object.Metadata{ID: id}
	next.Chunks.Set(4)
	require.NoError(t, d.Store(ctx, next))
	require.Equal(t, 2, next.Chunks.Count())
	require.True(t, next.Chunks.Contains(1))
	require.True(t, next.Chunks.Contains(4))
}

func TestMutationStripeFallback(t *testing.T) {
	d, _ := evictionFixture(t, 0, 10)
	var seen [256]*object.ID
	var a, b *object.ID
	for i := range len(seen) + 1 {
		b = object.NewID(fmt.Sprintf("https://example.org/%d", i))
		slot := b.Hash()[0]
		if a = seen[slot]; a != nil {
			break
		}
		seen[slot] = b
	}
	require.NotNil(t, a)
	store := func(id *object.ID, index uint32) *object.Metadata {
		t.Helper()
		md := &object.Metadata{ID: id}
		md.Chunks.Set(index)
		require.NoError(t, d.Store(t.Context(), md))
		return md
	}
	store(a, 0)
	require.Equal(t, 1, store(b, 1).Chunks.Count())
	require.True(t, store(a, 2).Chunks.Contains(0))
	const tail = maxMutationWords * 64
	store(a, tail)
	merged := store(a, 3)
	require.True(t, merged.Chunks.Contains(tail))
	require.False(t, merged.Chunks.Contains(1))
	require.Equal(t, 4, merged.Chunks.Count())
}

func TestEvictionFailures(t *testing.T) {
	key := object.NewID("http://example.org/0").Hash()
	t.Run("missing index entry", func(t *testing.T) {
		d, db := evictionFixture(t, 1, 1)
		delete(db.entries, string(key[:]))
		require.NoError(t, d.evictOne(key, true))
		require.Zero(t, d.Objects())
	})
	t.Run("refilled after a miss", func(t *testing.T) {
		d, db := evictionFixture(t, 1, 1)
		db.getErr = storage.ErrKeyNotFound
		require.NoError(t, d.evictOne(key, true))
		require.EqualValues(t, 1, d.Objects())
	})
	t.Run("catalog rejects eviction", func(t *testing.T) {
		d, db := evictionFixture(t, 1, 1)
		d.evictReplica = func(storage.Bucket, *object.ID) error { return io.ErrClosedPipe }
		require.ErrorIs(t, d.evictBatch(true), io.ErrClosedPipe)
		require.EqualValues(t, 1, d.Objects())
		require.Len(t, db.entries, 1)
	})
	t.Run("index delete fails", func(t *testing.T) {
		d, db := evictionFixture(t, 1, 1)
		db.deleteErr = os.ErrPermission
		require.ErrorIs(t, d.evictOne(key, true), os.ErrPermission)
		require.EqualValues(t, 1, d.Objects())
		require.Len(t, db.entries, 1)
	})
}

type failingDemotion struct {
	storage.Migration
	allowed bool
	calls   int
}

var _ storage.DemotionPolicy = (*failingDemotion)(nil)
var _ storage.Migration = (*failingDemotion)(nil)

func (m *failingDemotion) AllowDemotion(*object.Metadata, storage.Bucket) bool { return m.allowed }
func (m *failingDemotion) Demote(context.Context, *object.ID, storage.Bucket) error {
	m.calls++
	return io.ErrShortWrite
}

func TestEvictionDemotionFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed bool
		cancel  bool
		calls   int
	}{
		{"policy denies demotion", false, false, 0},
		{"demotion fails", true, false, 1},
		{"shutdown cancels demotion", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, db := evictionFixture(t, 1, 1)
			d.storeType = storage.TypeWarm
			m := &failingDemotion{allowed: tc.allowed}
			d.migration = m
			if tc.cancel {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				d.evictionCtx = ctx
			}
			err := d.evictOne(object.NewID("http://example.org/0").Hash(), true)
			require.Equal(t, tc.calls, m.calls)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
				require.EqualValues(t, 1, d.Objects())
				require.Len(t, db.entries, 1)
				return
			}
			require.NoError(t, err)
			require.Empty(t, db.entries)
			require.Zero(t, d.Objects())
		})
	}
}

func TestStorePreservesChunksOnIndexReadError(t *testing.T) {
	d, db := evictionFixture(t, 0, 10)
	id := object.NewID("https://example.org/large")
	const tail = maxMutationWords * 64 // Force a read instead of a bitmap cache hit.
	first := &object.Metadata{ID: id}
	first.Chunks.Set(tail)
	require.NoError(t, d.Store(t.Context(), first))

	next := &object.Metadata{ID: id}
	next.Chunks.Set(0)
	db.getErr = io.ErrUnexpectedEOF
	require.ErrorIs(t, d.Store(t.Context(), next), io.ErrUnexpectedEOF)
	stored := db.entries[string(id.Bytes())]
	require.True(t, stored.Chunks.Contains(tail))
	require.False(t, stored.Chunks.Contains(0))
	require.NoError(t, d.Store(t.Context(), next))
	require.True(t, next.Chunks.Contains(tail))
}
