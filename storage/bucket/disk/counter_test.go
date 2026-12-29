package disk

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/sharedkv"
)

type failingCounter struct {
	storage.SharedKV
	failIncr, failDecr bool
}

func (kv *failingCounter) Incr(ctx context.Context, key []byte, delta uint32) (uint32, error) {
	if kv.failIncr {
		return 0, io.ErrShortWrite
	}
	return kv.SharedKV.Incr(ctx, key, delta)
}

func (kv *failingCounter) Decr(ctx context.Context, key []byte, delta uint32) (uint32, error) {
	if kv.failDecr {
		return 0, io.ErrShortWrite
	}
	return kv.SharedKV.Decr(ctx, key, delta)
}

func checkDomainCount(t *testing.T, b storage.Bucket, kv storage.SharedKV, want int) {
	t.Helper()
	n, err := kv.GetCounter(t.Context(), []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.EqualValues(t, want, n)
	require.EqualValues(t, want, b.Objects())
}

func TestDomainCountAfterKVFailure(t *testing.T) {
	ctx := t.Context()
	d, _ := evictionFixture(t, 0, 10)
	kv := &failingCounter{SharedKV: sharedkv.NewMemSharedKV()}
	defer kv.Close()
	d.sharedkv = kv
	a := &object.Metadata{ID: object.NewID("https://example.org/a")}
	b := &object.Metadata{ID: object.NewID("https://example.org/b")}
	b.Chunks.Set(0)
	require.NoError(t, d.Store(ctx, a))

	// A refresh must retry a failed increment, including on a bitmap cache hit.
	kv.failIncr = true
	require.NoError(t, d.Store(ctx, b))
	kv.failIncr = false
	require.NoError(t, d.Store(ctx, b))
	require.NoError(t, d.Store(ctx, b))
	checkDomainCount(t, d, kv, 2)
	require.NoError(t, d.Discard(ctx, b.ID))
	checkDomainCount(t, d, kv, 1)

	// Dropping an uncounted object must not consume its neighbour's count.
	kv.failIncr = true
	require.NoError(t, d.Store(ctx, b))
	kv.failIncr = false
	require.NoError(t, d.Discard(ctx, b.ID))
	checkDomainCount(t, d, kv, 1)

	// A refill can cancel an outstanding decrement. Retrying Remove is idempotent.
	require.NoError(t, d.Store(ctx, b))
	kv.failDecr = true
	require.NoError(t, d.Discard(ctx, b.ID))
	kv.failDecr = false
	require.NoError(t, d.Store(ctx, b))
	checkDomainCount(t, d, kv, 2)
	kv.failDecr = true
	require.NoError(t, d.Remove(ctx, b.ID))
	kv.failDecr = false
	require.NoError(t, d.Remove(ctx, b.ID))
	require.NoError(t, d.Remove(ctx, b.ID))
	checkDomainCount(t, d, kv, 1)

	// Evicted objects may never be touched again. Retry even after a second failure.
	kv.failDecr = true
	require.NoError(t, d.Discard(ctx, a.ID))
	d.retryDomainCounts()
	kv.failDecr = false
	d.retryDomainCounts()
	checkDomainCount(t, d, kv, 0)
}

type pauseAfterDelete struct {
	storage.IndexDB
	deleted, resume chan struct{}
}

func (db pauseAfterDelete) Delete(ctx context.Context, key []byte) error {
	err := db.IndexDB.Delete(ctx, key)
	close(db.deleted)
	<-db.resume
	return err
}

func TestEvictionDuringDiscard(t *testing.T) {
	ctx := t.Context()
	d, db := evictionFixture(t, 0, 10)
	kv := sharedkv.NewMemSharedKV()
	defer kv.Close()
	d.sharedkv = kv
	id := object.NewID("https://example.org/file")
	require.NoError(t, d.Store(ctx, &object.Metadata{ID: id}))
	pause := pauseAfterDelete{db, make(chan struct{}), make(chan struct{})}
	d.indexdb = pause
	done := make(chan error, 1)
	go func() { done <- d.Discard(ctx, id) }()
	<-pause.deleted
	// Eviction sees a miss before Discard has updated the LRU and domain count.
	err := d.evictOne(id.Hash(), true)
	close(pause.resume)
	require.NoError(t, <-done)
	require.NoError(t, err)
	checkDomainCount(t, d, kv, 0)
}

type refillOnDemotion struct{ storage.Migration }

func (refillOnDemotion) Demote(ctx context.Context, id *object.ID, src storage.Bucket) error {
	if err := src.Discard(ctx, id); err != nil {
		return err
	}
	return src.Store(ctx, &object.Metadata{ID: id})
}

func TestEvictionKeepsRefillAfterDemotion(t *testing.T) {
	d, _ := evictionFixture(t, 0, 10)
	d.storeType = storage.TypeWarm
	d.migration = refillOnDemotion{}
	kv := sharedkv.NewMemSharedKV()
	defer kv.Close()
	d.sharedkv = kv
	id := object.NewID("https://example.org/file")
	require.NoError(t, d.Store(t.Context(), &object.Metadata{ID: id}))
	require.NoError(t, d.evictOne(id.Hash(), true))
	checkDomainCount(t, d, kv, 1)
}
