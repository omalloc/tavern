package memory_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
)

func writePart(t *testing.T, b storage.Bucket, id *object.ID, index uint32) {
	t.Helper()
	w, _, err := b.WriteChunkFile(t.Context(), id, index)
	require.NoError(t, err)
	_, err = io.WriteString(w, "ab")
	require.NoError(t, err)
	require.NoError(t, w.Close())
}

func TestStoreMergesCommittedChunks(t *testing.T) {
	ctx := t.Context()
	b := newMemoryBucket(t, 8)
	id := object.NewID("http://example.org/parts")
	base := &object.Metadata{ID: id, Size: 10, BlockSize: 2}
	writePart(t, b, id, 2)
	base.Chunks.Set(2)
	require.NoError(t, b.Store(ctx, base))

	// Both fills start with the same snapshot. Chunk 1 has bytes but no commit.
	left, right := base.Clone(), base.Clone()
	writePart(t, b, id, 1)
	writePart(t, b, id, 0)
	left.Chunks.Set(0)
	require.NoError(t, b.Store(ctx, left))
	writePart(t, b, id, 4)
	right.Chunks.Set(4)
	right.ExpiresAt = 123
	require.NoError(t, b.Store(ctx, right))

	got, err := b.Lookup(ctx, id)
	require.NoError(t, err)
	require.Equal(t, right.ExpiresAt, got.ExpiresAt)
	require.False(t, right.Chunks.Contains(0), "Store mutated the caller's snapshot")
	require.False(t, got.Chunks.Contains(1), "uncommitted chunk published")
	want := left.Clone()
	want.Chunks.Set(4)
	require.Equal(t, want.Chunks, got.Chunks)

	// A stale metadata-only update must not clear any committed bits.
	base.Chunks = nil
	require.NoError(t, b.Store(ctx, base))
	got, err = b.Lookup(ctx, id)
	require.NoError(t, err)
	require.Equal(t, want.Chunks, got.Chunks)
}

func TestStoreDoesNotMergeChangedChunks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*object.Metadata)
	}{
		{"size", func(m *object.Metadata) { m.Size++ }},
		{"block size", func(m *object.Metadata) { m.BlockSize++ }},
		{"etag", func(m *object.Metadata) { m.Headers.Set("ETag", `"new"`) }},
		{"last modified", func(m *object.Metadata) { m.Headers.Set("Last-Modified", "Wed, 21 Oct 2015 07:28:00 GMT") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			b := newMemoryBucket(t, 4)
			id := object.NewID("http://example.org/replace")
			first := &object.Metadata{ID: id, Size: 4, BlockSize: 2, Headers: make(http.Header)}
			first.Headers.Set("ETag", `"old"`)
			writePart(t, b, id, 0)
			first.Chunks.Set(0)
			require.NoError(t, b.Store(ctx, first))

			next := first.Clone()
			tc.change(next)
			writePart(t, b, id, 1)
			next.Chunks.Clear()
			next.Chunks.Set(1)
			require.NoError(t, b.Store(ctx, next))
			got, err := b.Lookup(ctx, id)
			require.NoError(t, err)
			require.Equal(t, next.Chunks, got.Chunks)
		})
	}
}
