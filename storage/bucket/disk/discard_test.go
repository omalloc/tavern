package disk_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/sharedkv"
)

func TestDiscardVaryIndex(t *testing.T) {
	ctx := t.Context()
	kv := sharedkv.NewMemSharedKV()
	t.Cleanup(func() { require.NoError(t, kv.Close()) })
	b := newTestBucket(t, kv)
	id := object.NewID("https://example.org/a")
	child := object.NewVirtualID(id.Path(), "gzip")
	// A self-reference and a missing variant must not prevent cleanup.
	parent := &object.Metadata{ID: id, Flags: object.FlagVaryIndex, VirtualKey: []string{"", "br", "gzip"}}
	variant := &object.Metadata{ID: child, Flags: object.FlagVaryCache}
	variant.Chunks.Set(0)
	path := writeChunk(t, b, child, 0, "abcd")
	require.NoError(t, b.Store(ctx, parent))
	require.NoError(t, b.Store(ctx, variant))
	require.NoError(t, b.DiscardWithHash(ctx, id.Hash()))
	require.NoFileExists(t, path)
	require.Zero(t, b.Objects())
	for _, key := range []*object.ID{id, child} {
		require.False(t, b.Exist(ctx, key.Bytes()))
		_, err := kv.Get(ctx, []byte("ix/"+b.ID()+"/"+key.Key()))
		require.ErrorIs(t, err, storage.ErrKeyNotFound)
	}
	count, err := kv.GetCounter(ctx, []byte("if/domain/example.org"))
	require.NoError(t, err)
	require.Zero(t, count)
	require.ErrorIs(t, b.DiscardWithHash(ctx, id.Hash()), storage.ErrKeyNotFound)
	require.ErrorIs(t, b.DiscardWithMessage(ctx, id, "again"), storage.ErrKeyNotFound)

	// Metadata can outlive its chunk on disk.
	require.NoError(t, b.Store(ctx, variant))
	require.NoError(t, b.DiscardWithMetadata(ctx, variant))
	require.Zero(t, b.Objects())
}
