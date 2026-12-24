package memory

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	_ "github.com/omalloc/tavern/storage/indexdb/pebble"
	"github.com/omalloc/tavern/storage/sharedkv"
)

func migrationBucket(t *testing.T, budget uint64) *memoryBucket {
	t.Helper()
	b, err := New(&storage.BucketConfig{MaxSizeBytes: budget}, sharedkv.NewEmpty())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	return b.(*memoryBucket)
}

func TestCopyChunkReservesActualLength(t *testing.T) {
	const size = 300 << 10
	m := migrationBucket(t, size)
	ctx := t.Context()
	id := object.NewID("http://example.org/tail")
	release, err := m.BeginMigration(id)
	require.NoError(t, err)
	w, _, err := m.WriteChunkFile(ctx, id, 4)
	require.NoError(t, err)
	defer w.Close()
	r, p := io.Pipe()
	defer p.Close()
	done := make(chan error, 1)
	go func() {
		defer r.Close()
		done <- w.(storage.MigrationChunkWriter).CopyChunk(r, size)
	}()

	// Pause after the first byte. The entire tail must already be charged
	// and no partial data may be readable.
	_, err = p.Write([]byte{1})
	require.NoError(t, err)
	m.mu.RLock()
	used, reserved := m.used, m.reserved
	m.mu.RUnlock()
	require.Zero(t, used)
	require.EqualValues(t, size, reserved)
	_, _, err = m.ReadChunkFile(ctx, id, 4)
	require.ErrorIs(t, err, os.ErrNotExist)
	other, _, err := m.WriteChunkFile(ctx, object.NewID("http://example.org/b"), 0)
	require.NoError(t, err)
	_, err = other.Write([]byte{2})
	require.ErrorIs(t, err, io.ErrShortWrite)
	require.NoError(t, other.Close())

	_, err = p.Write(bytes.Repeat([]byte{3}, size-1))
	require.NoError(t, err)
	require.NoError(t, p.Close())
	require.NoError(t, <-done)
	require.Zero(t, m.reserved)
	require.EqualValues(t, size, m.used)
	data := m.cache.Peek(id.Hash()).chunks[4].data
	require.Len(t, data, size)
	require.Equal(t, size, cap(data))
	release() // No Store. Roll back the completed but uncommitted chunk.
	require.Zero(t, m.used)
	require.Zero(t, m.cache.Len())
}

func TestCopyChunkRollsBackReservation(t *testing.T) {
	m := migrationBucket(t, 4)
	id := object.NewID("http://example.org/a")
	for _, tc := range []struct {
		name string
		src  io.Reader
		size int64
		want error
	}{
		{"short read", strings.NewReader("abc"), 4, io.ErrUnexpectedEOF},
		{"file grew", io.MultiReader(strings.NewReader("abcd"), strings.NewReader("e")), 4, io.ErrShortWrite},
		{"read error", io.MultiReader(strings.NewReader("abcd"), iotest.ErrReader(io.ErrClosedPipe)), 4, io.ErrClosedPipe},
		{"over budget", strings.NewReader("abcde"), 5, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, err := m.BeginMigration(id)
			require.NoError(t, err)
			w, _, err := m.WriteChunkFile(t.Context(), id, 0)
			require.NoError(t, err)
			require.ErrorIs(t, w.(storage.MigrationChunkWriter).CopyChunk(tc.src, tc.size), tc.want)
			require.NoError(t, w.Close())
			require.Zero(t, m.reserved)
			require.Zero(t, m.used)
			_, _, err = m.ReadChunkFile(t.Context(), id, 0)
			require.ErrorIs(t, err, os.ErrNotExist)
			release()
			require.Zero(t, m.cache.Len())
		})
	}
}

func TestCopyChunkCanceledDuringRead(t *testing.T) {
	m := migrationBucket(t, 4)
	id := object.NewID("http://example.org/a")
	release, err := m.BeginMigration(id)
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, _, err := m.WriteChunkFile(ctx, id, 0)
	require.NoError(t, err)
	defer w.Close()
	reader := readerFunc(func(b []byte) (int, error) {
		cancel()
		return copy(b, "abcd"), io.EOF
	})
	require.ErrorIs(t, w.(storage.MigrationChunkWriter).CopyChunk(reader, 4), context.Canceled)
	require.Zero(t, m.used)
	require.Zero(t, m.reserved)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
