package disk_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/bucket/disk"
	"github.com/omalloc/tavern/storage/sharedkv"
)

func TestHotReplicaReload(t *testing.T) {
	ctx := t.Context()
	cfg := testBucketConfig(t, storage.TypeHot)
	seed, err := disk.OpenReplica(cfg, sharedkv.NewEmpty())
	require.NoError(t, err)
	defer seed.Close()
	a := object.NewID("https://example.org/a")
	b := object.NewID("https://example.org/b")
	for _, id := range []*object.ID{a, b} {
		require.NoError(t, seed.Store(ctx, &object.Metadata{ID: id, LastRefUnix: 1, Refs: 3}))
	}
	require.NoError(t, seed.Close())

	kv := sharedkv.NewMemSharedKV()
	defer kv.Close()
	cfg.MaxObjectLimit = 1
	replica, err := disk.OpenReplica(cfg, kv)
	require.NoError(t, err)
	defer replica.Close()
	require.True(t, disk.AcceptReplica(replica))
	require.EqualValues(t, 2, replica.Objects())
	var seen []string
	require.NoError(t, replica.Iterate(ctx, func(md *object.Metadata) error {
		seen = append(seen, md.ID.Key())
		val, err := kv.Get(ctx, []byte("ix/"+replica.ID()+"/"+md.ID.Key()))
		require.NoError(t, err)
		require.Equal(t, md.ID.Bytes(), val)
		return nil
	}))
	require.ElementsMatch(t, []string{a.Key(), b.Key()}, seen)
	require.NoError(t, replica.Store(ctx, &object.Metadata{ID: a, LastRefUnix: 1}))
	n, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.EqualValues(t, 2, n)

	replica.Touch(ctx, object.NewID("https://example.org/missing"))
	replica.Touch(ctx, a)
	top := replica.TopK(1)
	require.Len(t, top, 1)
	fields := strings.Split(top[0], "@@")
	require.Len(t, fields, 3)
	require.Equal(t, a.Path(), fields[0])
	require.Equal(t, "4", fields[2])

	// The over-limit replica must wait for the catalog callback before eviction.
	require.Error(t, disk.SetReplicaEviction(replica, nil))
	evicted := make(chan string, 2)
	require.NoError(t, disk.SetReplicaEviction(replica, func(_ storage.Bucket, id *object.ID) error {
		evicted <- id.Key()
		return nil
	}))
	require.Eventually(t, func() bool { return replica.Objects() == 1 }, time.Second, time.Millisecond)
	require.Len(t, evicted, 1)
	require.Equal(t, b.Key(), <-evicted)
	require.True(t, replica.Exist(ctx, a.Bytes()))
	require.False(t, replica.Exist(ctx, b.Bytes()))
	require.NoError(t, replica.Close())
	n, err = kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}

func TestAsyncReloadCountsRefreshOnce(t *testing.T) {
	ctx := t.Context()
	cfg := testBucketConfig(t, storage.TypeWarm)
	seed, err := disk.OpenReplica(cfg, sharedkv.NewEmpty())
	require.NoError(t, err)
	defer seed.Close()
	md := &object.Metadata{ID: object.NewID("https://example.org/file")}
	require.NoError(t, seed.Store(ctx, md))
	require.NoError(t, seed.Close())

	cfg.AsyncLoad = true
	kv := sharedkv.NewMemSharedKV()
	defer kv.Close()
	b, err := disk.OpenReplica(cfg, kv)
	require.NoError(t, err)
	defer b.Close()
	require.NoError(t, b.Store(ctx, md))
	require.NoError(t, b.Close()) // Wait for the index scan regardless of which write won.
	n, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
}
