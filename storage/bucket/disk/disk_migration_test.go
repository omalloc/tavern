package disk_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/storage/bucket/disk"
	"github.com/omalloc/tavern/storage/bucket/memory"
	"github.com/omalloc/tavern/storage/sharedkv"
)

// MockMigration
type MockMigration struct {
	mock.Mock
}

func (m *MockMigration) Promote(ctx context.Context, id *object.ID, src storage.Bucket) error {
	args := m.Called(ctx, id, src.ID())
	return args.Error(0)
}

func (m *MockMigration) Demote(ctx context.Context, id *object.ID, src storage.Bucket) error {
	if err := m.Called(ctx, id, src.ID()).Error(0); err != nil {
		return err
	}
	return src.Discard(ctx, id)
}

func TestMigration_Promote(t *testing.T) {
	basepath := t.TempDir()
	shared := sharedkv.NewMemSharedKV()

	cfg := &storage.BucketConfig{
		Path:   basepath,
		DBPath: filepath.Join(basepath, ".indexdb"),
		DBType: "pebble",
		Driver: "native",
		Type:   storage.TypeWarm,
		Migration: &storage.MigrationConfig{
			Enabled: true,
			Promote: storage.PromoteConfig{
				MinHits: 2, // Changed to 2 for easier testing
				Window:  time.Minute,
			},
		},
		MaxObjectLimit: 100,
	}

	b, err := disk.New(cfg, shared)
	assert.NoError(t, err)
	defer shared.Close()

	mockMig := new(MockMigration)
	_ = b.SetMigration(mockMig)

	id := object.NewID("http://example.com/obj1")

	// Store object
	err = b.Store(context.Background(), &object.Metadata{
		ID:          id,
		Code:        200,
		Size:        100,
		LastRefUnix: time.Now().Unix(),
		Refs:        1,
	})
	assert.NoError(t, err)

	release := make(chan time.Time)
	mockMig.On("Promote", mock.Anything, mock.Anything, mock.Anything).WaitUntil(release).Return(nil)

	b.Touch(t.Context(), id)
	mockMig.AssertNotCalled(t, "Promote", mock.Anything, mock.Anything, mock.Anything)
	for range 32 {
		b.Touch(t.Context(), id)
	}
	close(release)
	assert.NoError(t, b.Close())
	mockMig.AssertNumberOfCalls(t, "Promote", 1)
}

func TestMigration_Demote(t *testing.T) {
	basepath := t.TempDir()
	shared := sharedkv.NewMemSharedKV()

	cfg := &storage.BucketConfig{
		Path:   basepath,
		DBPath: filepath.Join(basepath, ".indexdb"),
		DBType: "pebble",
		Driver: "native",
		Type:   storage.TypeWarm,
		Migration: &storage.MigrationConfig{
			Enabled: true,
			Demote: storage.DemoteConfig{
				MinHits:   10,
				Window:    time.Minute,
				Occupancy: 40, // Trigger at 40%
			},
		},
		MaxObjectLimit: 10,
	}

	b, err := disk.New(cfg, shared)
	assert.NoError(t, err)
	defer shared.Close()
	defer b.Close()

	mockMig := new(MockMigration)
	_ = b.SetMigration(mockMig)

	mockMig.On("Demote", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	// (11 items) 1 item demote
	for i := 0; i < 11; i++ {
		id := object.NewID(fmt.Sprintf("http://example.com/obj%d", i))
		_ = b.Store(context.Background(), &object.Metadata{
			ID:   id,
			Code: 200,
		})
	}

	require.Eventually(t, func() bool { return b.Objects() == 10 }, time.Second, time.Millisecond)
	mockMig.AssertNumberOfCalls(t, "Demote", 1)
}

func requireChunk(t *testing.T, b storage.Bucket, id *object.ID, index uint32, want string) {
	t.Helper()
	r, _, err := b.ReadChunkFile(t.Context(), id, index)
	require.NoError(t, err)
	data, err := io.ReadAll(r)
	require.NoError(t, r.Close())
	require.NoError(t, err)
	require.Equal(t, want, string(data))
}

func TestDiskMigrationRetry(t *testing.T) {
	ctx := t.Context()
	warm := newTestBucket(t, sharedkv.NewEmpty())
	cfg := testBucketConfig(t, storage.TypeCold)
	cfg.Migration = &storage.MigrationConfig{
		Enabled: true,
		Demote:  storage.DemoteConfig{PerDiskBytesPerSecond: 1024},
	}
	cold, err := disk.New(cfg, sharedkv.NewEmpty())
	require.NoError(t, err)
	defer cold.Close()

	id := object.NewID("https://example.org/file")
	md := &object.Metadata{ID: id, Size: 6, BlockSize: 4}
	md.Chunks.Set(0)
	md.Chunks.Set(1)
	require.NoError(t, warm.Store(ctx, md))
	require.ErrorIs(t, warm.Migrate(ctx, id, cold), os.ErrNotExist)
	require.True(t, warm.Exist(ctx, id.Bytes()))

	first := writeChunk(t, warm, id, 0, "abcd")
	tail := writeChunk(t, warm, id, 1, "ef")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, warm.Migrate(cancelled, id, cold), context.Canceled)
	require.FileExists(t, first)
	require.FileExists(t, tail)
	require.True(t, warm.Exist(ctx, id.Bytes()))
	require.False(t, cold.Exist(ctx, id.Bytes()))
	files, err := filepath.Glob(id.WPathSlice(cfg.Path, 0) + "*")
	require.NoError(t, err)
	require.Empty(t, files)

	require.NoError(t, warm.Migrate(ctx, id, cold))
	require.NoFileExists(t, first)
	require.NoFileExists(t, tail)
	require.ErrorIs(t, warm.Migrate(ctx, id, cold), storage.ErrKeyNotFound)
	requireChunk(t, cold, id, 0, "abcd")
	requireChunk(t, cold, id, 1, "ef")
	require.NoError(t, cold.Migrate(ctx, id, warm))
	requireChunk(t, warm, id, 0, "abcd")
	requireChunk(t, warm, id, 1, "ef")
	require.NoError(t, cold.Close())
	require.ErrorIs(t, warm.Migrate(ctx, id, cold), os.ErrClosed)
	require.True(t, warm.Exist(ctx, id.Bytes()))
}

func TestMigrationToMemory(t *testing.T) {
	src := newTestBucket(t, sharedkv.NewEmpty())
	dst, err := memory.New(&storage.BucketConfig{
		Driver: storage.TypeInMemory, Type: storage.TypeHot, MaxSizeBytes: 3,
	}, sharedkv.NewEmpty())
	require.NoError(t, err)
	defer dst.Close()

	for _, tc := range []struct {
		name        string
		size, block uint64
		index       uint32
		data        string
		wantErr     string
	}{
		{"over capacity", 4, 4, 0, "abcd", "capacity"},
		{"index out of bounds", 6, 4, 2, "ab", "outside object size"},
		{"unknown size", 0, 1, 1, "ef", "exceeds metadata bounds"},
		{"short tail", 6, 4, 1, "e", "expected 2"},
		{"long tail", 6, 4, 1, "efg", "expected 2"},
		{"only tail cached", 6, 4, 1, "ef", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			id := object.NewID("https://example.org/" + t.Name())
			md := &object.Metadata{ID: id, Size: tc.size, BlockSize: tc.block}
			md.Chunks.Set(tc.index)
			path := writeChunk(t, src, id, tc.index, tc.data)
			require.NoError(t, src.Store(ctx, md))
			err := src.Migrate(ctx, id, dst)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				requireChunk(t, src, id, tc.index, tc.data)
				require.True(t, src.Exist(ctx, id.Bytes()))
				require.False(t, dst.Exist(ctx, id.Bytes()))
				return
			}
			require.NoError(t, err)
			require.NoFileExists(t, path)
			require.True(t, dst.Exist(ctx, id.Bytes()))
			requireChunk(t, dst, id, tc.index, tc.data)
		})
	}
}
