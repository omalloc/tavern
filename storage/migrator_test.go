package storage_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/storage"
)

func TestMemoryHotEviction(t *testing.T) {
	t.Run("object limit", func(t *testing.T) { testMemoryHotEviction(t, 1, 40) })
	t.Run("byte limit", func(t *testing.T) { testMemoryHotEviction(t, 10, 20) })
}

func testMemoryHotEviction(t *testing.T, maxObjects int, maxBytes uint64) {
	ctx := t.Context()
	s, err := storage.NewMigrator(&conf.Storage{
		Driver: "native", DBType: "pebble", DBPath: ".indexdb",
		Migration: &conf.Migration{Enabled: true},
		Buckets: []*conf.Bucket{
			{Path: t.TempDir(), Type: storagev1.TypeWarm, MaxObjectLimit: 10},
			{Path: "inmemory", Type: storagev1.TypeHot, Driver: "memory", MaxObjectLimit: maxObjects, MaxSizeBytes: maxBytes},
		},
	}, log.DefaultLogger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	first := object.NewID("http://example.com/a")
	second := object.NewID("http://example.com/b")
	warm := s.SelectLayer(ctx, first, storagev1.TypeWarm)
	hot := s.SelectLayer(ctx, first, storagev1.TypeHot)
	for _, id := range []*object.ID{first, second} {
		w, _, err := warm.WriteChunkFile(ctx, id, 0)
		require.NoError(t, err)
		_, err = io.WriteString(w, id.Key())
		require.NoError(t, err)
		require.NoError(t, w.Close())
		md := &object.Metadata{ID: id, Size: uint64(len(id.Key()))}
		md.Chunks.Set(0)
		require.NoError(t, warm.Store(ctx, md))
		require.Same(t, warm, s.Select(ctx, id))
		require.NoError(t, s.(storagev1.Migration).Promote(ctx, id, warm))
		require.Same(t, hot, s.Select(ctx, id))
	}

	require.EqualValues(t, 1, hot.Objects())
	_, err = hot.Lookup(ctx, first)
	require.ErrorIs(t, err, storagev1.ErrKeyNotFound)
	_, _, err = hot.ReadChunkFile(ctx, first, 0)
	require.Error(t, err)
	_, err = s.SharedKV().Get(ctx, []byte("ix/"+hot.ID()+"/"+first.Key()))
	require.ErrorIs(t, err, storagev1.ErrKeyNotFound)
	require.True(t, warm.Exist(ctx, first.Bytes()))
	r, _, err := warm.ReadChunkFile(ctx, first, 0)
	require.NoError(t, err)
	defer r.Close()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, first.Key(), string(data))
	require.EqualValues(t, 1, warm.Objects())

	// A failed promotion must leave the only complete copy on disk.
	large := object.NewID("http://example.com/large")
	md := &object.Metadata{ID: large, Size: 48, BlockSize: 16}
	for i := range uint32(3) {
		w, _, err := warm.WriteChunkFile(ctx, large, i)
		require.NoError(t, err)
		_, err = io.WriteString(w, "0123456789abcdef")
		require.NoError(t, err)
		require.NoError(t, w.Close())
		md.Chunks.Set(i)
	}
	require.NoError(t, warm.Store(ctx, md))
	require.Error(t, warm.Migrate(ctx, large, hot))
	require.True(t, warm.Exist(ctx, large.Bytes()))
	require.False(t, hot.Exist(ctx, large.Bytes()))
	_, _, err = hot.ReadChunkFile(ctx, large, 0)
	require.Error(t, err)
	require.True(t, hot.Exist(ctx, second.Bytes()))
}
