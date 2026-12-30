package storage_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	storagev1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/storage"
	_ "github.com/omalloc/tavern/storage/bucket/disk"
	_ "github.com/omalloc/tavern/storage/indexdb/pebble"
)

func TestCloseSwitchesToEmptyBucket(t *testing.T) {
	for _, mode := range []string{"native", "diraware", "migration"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, err := storage.New(&conf.Storage{
				Driver: "native", DBType: "pebble", DBPath: ".indexdb",
				DirAware:  &conf.DirAware{Enabled: mode == "diraware", StorePath: t.TempDir()},
				Migration: &conf.Migration{Enabled: mode == "migration"},
				Buckets:   []*conf.Bucket{{Path: t.TempDir(), Type: storagev1.TypeWarm}},
			}, log.DefaultLogger)
			require.NoError(t, err)
			id := object.NewID("http://example.com/file")
			old := s.Select(ctx, id)
			md := &object.Metadata{ID: id}
			require.NoError(t, old.Store(ctx, md))

			// Keep an iterator open so the handoff can be checked during Close.
			entered, release := make(chan struct{}), make(chan struct{})
			iterated := make(chan error, 1)
			go func() {
				iterated <- old.Iterate(ctx, func(*object.Metadata) error {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
					}
					return nil
				})
			}()
			select {
			case <-entered:
			case err := <-iterated:
				t.Fatalf("iterator returned without visiting the stored object: %v", err)
			}
			closed := make(chan error, 1)
			go func() { closed <- s.Close() }()
			require.Eventually(t, func() bool {
				return s.Select(ctx, id).Type() == storagev1.TypeEmpty
			}, time.Second, time.Millisecond)
			close(release)
			require.NoError(t, <-iterated)
			require.NoError(t, <-closed)
			_, err = s.Select(ctx, id).Lookup(ctx, id)
			require.ErrorIs(t, err, storagev1.ErrKeyNotFound)
			_, err = old.Lookup(ctx, id)
			require.ErrorIs(t, err, os.ErrClosed)
			require.ErrorIs(t, old.Store(ctx, md), os.ErrClosed)
			require.ErrorIs(t, s.SharedKV().Set(ctx, id.Bytes(), nil), os.ErrClosed)
			require.NoError(t, s.Close())
		})
	}
}

func TestBucketWeightBounds(t *testing.T) {
	for weight, want := range map[int]int{-1: 100, 0: 100, 1: 1, 1000: 1000, 1001: 1000} {
		cfg := storagev1.BucketConfig{Weight: weight}
		require.Equal(t, want, cfg.SelectionWeight(), "weight %d", weight)
	}
}

func TestWeightedSelect(t *testing.T) {
	t.Chdir(t.TempDir())
	var cfg conf.Storage
	require.NoError(t, yaml.Unmarshal([]byte(`
driver: native
db_type: pebble
db_path: .indexdb
diraware: {enabled: false}
buckets:
  - path: cache1
  - path: cache2
    weight: 300
  - path: inmemory
    driver: memory
    weight: 200
  - path: mem2
    driver: memory
    weight: 400
`), &cfg))
	s, err := storage.New(&cfg, log.DefaultLogger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	weights := map[string]int{"cache1": 100, "cache2": 300, "/": 200, "mem2": 400}
	buckets := s.Buckets()
	require.Len(t, buckets, len(weights))
	for _, b := range buckets {
		require.Equal(t, weights[b.ID()], b.Weight(), b.ID())
	}

	const samples = 10_000
	counts := make(map[string]int)
	for i := range samples {
		id := object.NewID("http://example.com/" + strconv.Itoa(i))
		b := s.Select(t.Context(), id)
		require.NotNil(t, b)
		require.Same(t, b, s.Select(t.Context(), id))
		counts[b.ID()]++
	}
	for id, weight := range weights {
		require.InDelta(t, float64(weight)/1000, float64(counts[id])/samples, 0.03, id)
	}
}

func TestSelect(t *testing.T) {
	dir := t.TempDir()

	s, err := storage.New(&conf.Storage{
		DBType:          "pebble",
		Driver:          "native",
		AsyncLoad:       true,
		EvictionPolicy:  "lru",
		SelectionPolicy: "hashring",
		Buckets: []*conf.Bucket{
			{Path: filepath.Join(dir, "/cache1"), Type: storagev1.TypeWarm},
			{Path: filepath.Join(dir, "/cache2"), Type: storagev1.TypeWarm},
		},
	}, log.DefaultLogger)
	if err != nil {
		t.Fatal(err)
	}

	cacheKey := object.NewID("http://www.example.com/path/to/1K.bin")

	bucket := s.Select(context.Background(), cacheKey)

	if bucket == nil {
		t.Fatal("no bucket selected")
	}

	_ = bucket.Store(context.Background(), &object.Metadata{
		ID:      cacheKey,
		Chunks:  nil,
		Parts:   nil,
		Size:    1024,
		Code:    200,
		Headers: make(http.Header),
		Flags:   object.FlagCache,
	})

	md, err := bucket.Lookup(context.Background(), cacheKey)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("object metadata: %+v", md)
}
