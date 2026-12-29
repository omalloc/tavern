package storage

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/bucket/disk"
	"github.com/omalloc/tavern/storage/sharedkv"
)

type refillAfterDiscard struct {
	v1.Bucket
	refill func()
}

func (b *refillAfterDiscard) DiscardWithHash(ctx context.Context, hash object.IDHash) error {
	if err := b.Bucket.DiscardWithHash(ctx, hash); err != nil {
		return err
	}
	if b.refill != nil {
		b.refill()
		b.refill = nil
	}
	return nil
}

func TestDirectoryPurgePreservesRefill(t *testing.T) {
	for _, mode := range []string{"native", "migration"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			kv := sharedkv.NewMemSharedKV()
			defer kv.Close()
			b, err := disk.OpenReplica(&v1.BucketConfig{
				Path: dir, DBPath: filepath.Join(dir, ".indexdb"), DBType: "pebble", Type: v1.TypeWarm,
			}, kv)
			require.NoError(t, err)
			defer b.Close()
			const prefix = "https://example.org/dir/"
			a, z := object.NewID(prefix+"a"), object.NewID(prefix+"z")
			store := func(id *object.ID) {
				md := &object.Metadata{ID: id, Size: 2, BlockSize: 2}
				md.Chunks.Set(0)
				require.NoError(t, b.Store(ctx, md))
			}
			put := func(id *object.ID) {
				w, _, err := b.WriteChunkFile(ctx, id, 0)
				require.NoError(t, err)
				_, err = w.Write([]byte("ok"))
				require.NoError(t, err)
				require.NoError(t, w.Close())
				store(id)
			}

			// Refill after the bucket has removed the old object but before PURGE returns.
			buckets := []v1.Bucket{&refillAfterDiscard{b, func() { put(a) }}}
			var s v1.Storage = &nativeStorage{warmlBucket: buckets, sharedkv: kv}
			if mode == "migration" {
				s = &migratorStorage{warmBucket: buckets, sharedkv: kv}
			}
			purge := func() { require.NoError(t, s.PURGE(prefix, v1.PurgeControl{Dir: true, Hard: true})) }
			put(a)
			purge()
			require.True(t, b.Exist(ctx, a.Bytes()))
			store(a) // A hot refresh can skip writing the reverse index.
			put(z)   // One index hit prevents a fallback scan from masking a missing entry.
			purge()
			for _, id := range []*object.ID{a, z} {
				require.False(t, b.Exist(ctx, id.Bytes()))
				require.NoFileExists(t, id.WPathSlice(dir, 0))
			}
		})
	}
}
