package storage_test

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/storage"
)

func TestWarmColdMigration(t *testing.T) {
	ctx := t.Context()
	s, err := storage.NewMigrator(&conf.Storage{
		Driver: "native", DBType: "pebble", DBPath: ".indexdb",
		Migration: &conf.Migration{Enabled: true, Promote: conf.Promote{
			MinHits: 2, Window: time.Minute, MaxConcurrency: 1,
			Cooldown: new(time.Duration), // Retry immediately after releasing a slot.
		}},
		Buckets: []*conf.Bucket{
			{Path: t.TempDir(), Type: storagev1.TypeCold, MaxObjectLimit: 10},
			{Path: t.TempDir(), Type: storagev1.TypeNormal, MaxObjectLimit: 1},
		},
	}, log.DefaultLogger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	policy := s.(storagev1.PromotionPolicy)
	require.False(t, policy.CanPromote(storagev1.TypeWarm))
	require.True(t, policy.CanPromote(storagev1.TypeCold))
	require.True(t, policy.TryAcquirePromotion())
	require.False(t, policy.TryAcquirePromotion())

	// An exhausted promotion budget must not prevent eviction to cold.
	first := object.NewID("http://example.org/first")
	second := object.NewID("http://example.org/second")
	warm := s.SelectLayer(ctx, first, storagev1.TypeWarm)
	cold := s.SelectLayer(ctx, first, storagev1.TypeCold)
	for _, id := range []*object.ID{first, second} {
		require.NoError(t, warm.Store(ctx, &object.Metadata{ID: id, LastRefUnix: time.Now().Unix()}))
	}
	require.Eventually(t, func() bool {
		return warm.Objects() == 1 && cold.Objects() == 1
	}, time.Second, time.Millisecond)
	require.Same(t, cold, s.Select(ctx, first))
	require.NoError(t, warm.Discard(ctx, second))

	cold.Touch(ctx, first)
	cold.Touch(ctx, first)
	require.True(t, cold.Exist(ctx, first.Bytes()))
	policy.ReleasePromotion()
	cold.Touch(ctx, first)
	require.Eventually(t, func() bool {
		return warm.Exist(ctx, first.Bytes()) && !cold.Exist(ctx, first.Bytes())
	}, time.Second, time.Millisecond)
	require.NoError(t, s.Close())
	require.False(t, policy.TryAcquirePromotion())
}

func TestMemoryHotEviction(t *testing.T) {
	t.Run("object limit", func(t *testing.T) { testMemoryHotEviction(t, 1, 40) })
	t.Run("byte limit", func(t *testing.T) { testMemoryHotEviction(t, 10, 20) })
}

func newMemoryHotMigrator(t *testing.T, maxObjects int, maxBytes uint64) storagev1.Migrator {
	t.Helper()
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
	return s
}

func testMemoryHotEviction(t *testing.T, maxObjects int, maxBytes uint64) {
	ctx := t.Context()
	s := newMemoryHotMigrator(t, maxObjects, maxBytes)
	policy := s.(storagev1.PromotionPolicy)
	require.True(t, policy.CanPromote(storagev1.TypeWarm))
	require.False(t, policy.CanPromote(storagev1.TypeHot))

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
	_, err := hot.Lookup(ctx, first)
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

// Interleave a second promotion after all writers close but before Store.
type interleavedTarget struct {
	storagev1.Bucket
	beforeStore func()
}

var _ storagev1.MigrationTarget = (*interleavedTarget)(nil)

func (b *interleavedTarget) BeginMigration(id *object.ID) (func(), error) {
	return storagev1.BeginMigration(b.Bucket, id)
}

func (b *interleavedTarget) Store(ctx context.Context, md *object.Metadata) error {
	b.beforeStore()
	return b.Bucket.Store(ctx, md)
}

func TestPromotionProtectsUncommittedChunks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  int
		budget uint64
	}{
		{"byte limit", 2, 4},
		{"object limit", 1, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := newMemoryHotMigrator(t, tc.limit, tc.budget)
			a := object.NewID("http://example.org/a")
			b := object.NewID("http://example.org/b")
			warm := s.SelectLayer(ctx, a, storagev1.TypeWarm)
			hot := s.SelectLayer(ctx, a, storagev1.TypeHot)
			seed := func(id *object.ID, chunks ...string) {
				md := &object.Metadata{ID: id, BlockSize: 2}
				for i, data := range chunks {
					w, _, err := warm.WriteChunkFile(ctx, id, uint32(i))
					require.NoError(t, err)
					_, err = io.WriteString(w, data)
					require.NoError(t, err)
					require.NoError(t, w.Close())
					md.Size += uint64(len(data))
					md.Chunks.Set(uint32(i))
				}
				require.NoError(t, warm.Store(ctx, md))
			}
			seed(a, "aa")
			seed(b, "bb", "b")
			target := &interleavedTarget{Bucket: hot, beforeStore: func() {
				require.False(t, hot.Exist(ctx, a.Bytes()))
				// Under the byte limit B fits one chunk, but cannot finish.
				require.ErrorIs(t, warm.Migrate(ctx, b, hot), io.ErrShortWrite)
				require.True(t, warm.Exist(ctx, b.Bytes()))
				_, _, err := hot.ReadChunkFile(ctx, b, 0)
				require.ErrorIs(t, err, os.ErrNotExist)
			}}
			require.NoError(t, warm.Migrate(ctx, a, target))
			require.True(t, hot.Exist(ctx, a.Bytes()))
			require.False(t, warm.Exist(ctx, a.Bytes()))

			// Both guards must be released. B can retry and demote A.
			require.NoError(t, warm.Migrate(ctx, b, hot))
			require.True(t, hot.Exist(ctx, b.Bytes()))
			require.True(t, warm.Exist(ctx, a.Bytes()))
			require.EqualValues(t, 1, hot.Objects())
		})
	}
}
