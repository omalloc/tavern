package disk

import (
	"context"
	"fmt"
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
	entries map[string]*object.Metadata
}

func (db *evictionIndex) Close() error { return nil }

func (db *evictionIndex) Get(_ context.Context, key []byte) (*object.Metadata, error) {
	md, ok := db.entries[string(key)]
	if !ok {
		return nil, storage.ErrKeyNotFound
	}
	return md, nil
}

func (db *evictionIndex) Delete(_ context.Context, key []byte) error {
	delete(db.entries, string(key))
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
		require.NoFileExists(t, path)
		samples <- reading{used: 82}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Len(t, db.entries, 6)
		samples <- reading{used: 80}
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.Len(t, db.entries, 6)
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

func (db *evictionIndex) Set(_ context.Context, key []byte, md *object.Metadata) error {
	db.entries[string(key)] = md
	return nil
}
