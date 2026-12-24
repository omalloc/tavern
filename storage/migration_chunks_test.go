package storage_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
)

func putMigrationChunk(t *testing.T, b storage.Bucket, md *object.Metadata, index uint32, data []byte) {
	t.Helper()
	w, _, err := b.WriteChunkFile(t.Context(), md.ID, index)
	require.NoError(t, err)
	n, err := w.Write(data)
	require.NoError(t, err)
	require.Equal(t, len(data), n)
	require.NoError(t, w.Close())
	md.Chunks.Set(index)
}

func TestMigrationPreservesTail(t *testing.T) {
	const block, tail = 512 << 10, 300 << 10
	const total = 4*block + tail
	for _, tc := range []struct {
		name   string
		first  uint32
		budget uint64
	}{
		{"complete", 0, total},
		{"only tail cached", 4, tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := newMemoryHotMigrator(t, 1, tc.budget)
			id := object.NewID("http://example.org/video")
			warm := s.SelectLayer(ctx, id, storage.TypeWarm)
			hot := s.SelectLayer(ctx, id, storage.TypeHot)
			md := &object.Metadata{ID: id, Size: total, BlockSize: block}
			chunks := map[uint32][]byte{}
			for i := tc.first; i <= 4; i++ {
				size := block
				if i == 4 {
					size = tail
				}
				body := bytes.Repeat([]byte{byte(i + 1)}, size)
				body[size-1] = 0 // A real trailing zero must also survive.
				chunks[i] = body
				putMigrationChunk(t, warm, md, i, body)
			}
			require.NoError(t, warm.Store(ctx, md))

			check := func(b storage.Bucket) {
				t.Helper()
				got, err := b.Lookup(ctx, id)
				require.NoError(t, err)
				require.EqualValues(t, total, got.Size)
				require.EqualValues(t, block, got.BlockSize)
				require.Equal(t, md.Chunks, got.Chunks)
				var bytesStored int64
				for i, expected := range chunks {
					f, _, err := b.ReadChunkFile(ctx, id, i)
					require.NoError(t, err)
					fi, err := f.Stat()
					require.NoError(t, err)
					require.EqualValues(t, len(expected), fi.Size(), "chunk %d", i)
					body, err := io.ReadAll(f)
					require.NoError(t, err)
					require.NoError(t, f.Close())
					require.True(t, bytes.Equal(expected, body), "chunk %d content changed", i)
					bytesStored += fi.Size()
				}
				require.EqualValues(t, tc.budget, bytesStored)
			}
			require.NoError(t, warm.Migrate(ctx, id, hot))
			require.False(t, warm.Exist(ctx, id.Bytes()))
			check(hot)
			require.NoError(t, hot.Migrate(ctx, id, warm))
			require.False(t, hot.Exist(ctx, id.Bytes()))
			check(warm)
		})
	}
}

type rejectMetadata struct {
	storage.Bucket
	storage.MigrationTarget
}

func (rejectMetadata) Store(context.Context, *object.Metadata) error { return io.ErrClosedPipe }

func TestMigrationRollsBackChunks(t *testing.T) {
	ctx := t.Context()
	s := newMemoryHotMigrator(t, 1, 6)
	id := object.NewID("http://example.org/rollback")
	warm := s.SelectLayer(ctx, id, storage.TypeWarm)
	hot := s.SelectLayer(ctx, id, storage.TypeHot)
	md := &object.Metadata{ID: id, Size: 6, BlockSize: 4}
	putMigrationChunk(t, warm, md, 0, []byte("abcd"))
	putMigrationChunk(t, warm, md, 1, []byte("ef"))
	require.NoError(t, warm.Store(ctx, md))

	checkRollback := func(tail string) {
		t.Helper()
		require.True(t, warm.Exist(ctx, id.Bytes()))
		require.False(t, hot.Exist(ctx, id.Bytes()))
		for i, part := range []string{"abcd", tail} {
			data, err := os.ReadFile(id.WPathSlice(warm.Path(), uint32(i)))
			require.NoError(t, err)
			require.Equal(t, part, string(data))
			_, _, err = hot.ReadChunkFile(ctx, id, uint32(i))
			require.ErrorIs(t, err, os.ErrNotExist)
		}
	}
	for _, tail := range []string{"e", "efg"} {
		putMigrationChunk(t, warm, md, 1, []byte(tail))
		require.Error(t, warm.Migrate(ctx, id, hot))
		checkRollback(tail)
	}

	putMigrationChunk(t, warm, md, 1, []byte("ef"))
	target := rejectMetadata{hot, hot.(storage.MigrationTarget)}
	require.ErrorIs(t, warm.Migrate(ctx, id, target), io.ErrClosedPipe)
	checkRollback("ef")
	// A successful retry needs the entire budget and the object slot.
	require.NoError(t, warm.Migrate(ctx, id, hot))
	require.True(t, hot.Exist(ctx, id.Bytes()))
}
