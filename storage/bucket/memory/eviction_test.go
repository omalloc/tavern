package memory_test

import (
	"fmt"
	"io"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/bucket/memory"
	"github.com/omalloc/tavern/storage/sharedkv"
)

func newMemoryBucket(t *testing.T, budget uint64) storage.Bucket {
	t.Helper()
	b, err := memory.New(&storage.BucketConfig{MaxSizeBytes: budget}, sharedkv.NewEmpty())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	return b
}

func TestChunkBudget(t *testing.T) {
	ctx := t.Context()
	b := newMemoryBucket(t, 6)
	write := func(id *object.ID, index uint32, body string) {
		t.Helper()
		w, _, err := b.WriteChunkFile(ctx, id, index)
		require.NoError(t, err)
		_, err = io.WriteString(w, body)
		require.NoError(t, err)
		require.NoError(t, w.Close())
	}

	a, bID := object.NewID("http://example.com/a"), object.NewID("http://example.com/b")
	write(a, 0, "abcd")
	write(a, 0, "ab")
	write(a, 1, "cd")
	md := &object.Metadata{ID: a, Size: 100, BlockSize: 2}
	md.Chunks.Set(0)
	md.Chunks.Set(1)
	require.NoError(t, b.Store(ctx, md))
	write(bID, 0, "ef")
	require.True(t, b.Exist(ctx, a.Bytes()))
	require.False(t, b.Exist(ctx, bID.Bytes()))
	r, _, err := b.ReadChunkFile(ctx, a, 0)
	require.NoError(t, err)
	defer r.Close()

	write(bID, 1, "g")
	require.False(t, b.Exist(ctx, a.Bytes()))
	require.Zero(t, b.Objects())
	for _, i := range []uint32{0, 1} {
		_, _, err := b.ReadChunkFile(ctx, a, i)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "ab", string(body))

	require.NoError(t, b.Discard(ctx, bID))
	write(a, 0, "123456")
	require.NoError(t, b.Store(ctx, &object.Metadata{ID: a}))
	require.NoError(t, b.Discard(ctx, a))
	require.Zero(t, b.Objects())
	require.False(t, b.Exist(ctx, a.Bytes()))
}

func TestConcurrentUncommittedChunks(t *testing.T) {
	ctx := t.Context()
	b := newMemoryBucket(t, 8)
	var wg sync.WaitGroup
	ids := make([]*object.ID, 64)
	for i := range ids {
		id := object.NewID(fmt.Sprintf("http://example.com/%d", i))
		ids[i] = id
		wg.Go(func() {
			w, _, err := b.WriteChunkFile(ctx, id, 0)
			if err != nil {
				t.Error(err)
				return
			}
			defer w.Close()
			if _, err := io.WriteString(w, "ab"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	count := 0
	for _, id := range ids {
		r, _, err := b.ReadChunkFile(ctx, id, 0)
		if err == nil {
			count++
			require.NoError(t, r.Close())
		} else {
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
	require.Equal(t, 4, count)
	require.Zero(t, b.Objects())
}

func TestChunkWriterReplacement(t *testing.T) {
	ctx := t.Context()
	b := newMemoryBucket(t, 4)
	id := object.NewID("http://example.com/a")
	w, _, err := b.WriteChunkFile(ctx, id, 0)
	require.NoError(t, err)
	defer w.Close()
	_, err = io.WriteString(w, "ab")
	require.NoError(t, err)
	next, _, err := b.WriteChunkFile(ctx, id, 0)
	require.NoError(t, err)
	defer next.Close()
	_, err = io.WriteString(next, "cd")
	require.NoError(t, err)
	_, err = io.WriteString(w, "ef")
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = io.WriteString(next, "ef")
	require.NoError(t, err)
	_, err = io.WriteString(next, "g")
	require.ErrorIs(t, err, io.ErrShortWrite)
	_, _, err = b.ReadChunkFile(ctx, id, 0)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestMigrationProtectsActiveWriter(t *testing.T) {
	ctx := t.Context()
	b, err := memory.New(&storage.BucketConfig{MaxSizeBytes: 4, MaxObjectLimit: 2}, sharedkv.NewEmpty())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })

	parent := object.NewID("http://example.org/a")
	id := object.NewVirtualID(parent.Path(), "gzip")
	require.NoError(t, b.Store(ctx, &object.Metadata{
		ID: parent, Flags: object.FlagVaryIndex, VirtualKey: []string{"gzip"},
	}))
	b.Touch(ctx, parent) // The variant will be the least frequently used key.

	release, err := storage.BeginMigration(b, id)
	require.NoError(t, err)
	defer release()
	_, err = storage.BeginMigration(b, id)
	require.ErrorIs(t, err, os.ErrExist)
	w, _, err := b.WriteChunkFile(ctx, id, 0)
	require.NoError(t, err)
	_, err = io.WriteString(w, "a")
	require.NoError(t, err)

	// Evict the next eligible entry (parent), without cascading to the
	// variant while its writer is between two calls to Write.
	other := object.NewID("http://example.org/b")
	next, _, err := b.WriteChunkFile(ctx, other, 0)
	require.NoError(t, err)
	_, err = io.WriteString(next, "bb")
	require.NoError(t, err)
	require.False(t, b.Exist(ctx, parent.Bytes()))
	_, err = io.WriteString(w, "a")
	require.NoError(t, err)
	require.NoError(t, w.Close())
	md := &object.Metadata{ID: id, Size: 2, BlockSize: 2}
	md.Chunks.Set(0)
	require.NoError(t, b.Store(ctx, md))

	// The source still needs to be removed after the target is committed.
	_, err = io.WriteString(next, "b")
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.NoError(t, next.Close())
	r, _, err := b.ReadChunkFile(ctx, id, 0)
	require.NoError(t, err)
	defer r.Close()
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "aa", string(body))
}
