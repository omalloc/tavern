package disk_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/storage/bucket/disk"
	"github.com/omalloc/tavern/storage/sharedkv"
)

// BenchmarkDiskWrite measures hot metadata updates and new objects with real chunk files.
// Limit Chunk64K separately because 4096 writes create 256 MiB per run.
//
//	GOMAXPROCS=8 go test ./storage/bucket/disk -run '^$' -bench '^BenchmarkDiskWrite$/^Hot' -benchtime=65536x -benchmem -count=10
//	GOMAXPROCS=8 go test ./storage/bucket/disk -run '^$' -bench '^BenchmarkDiskWrite$/^Chunk64K$' -benchtime=4096x -benchmem -count=10
func BenchmarkDiskWrite(b *testing.B) {
	// Bucket startup logs would split the benchmark lines read by benchstat.
	defer log.SetLogger(log.GetLogger())
	log.SetLogger(log.NewStdLogger(io.Discard))

	for _, tc := range []struct {
		name    string
		chunks  int
		files   bool
		workers []int
	}{
		{"HotKey", 1, false, []int{8, 64, 256}},
		{"HotMerge130", 130, false, []int{8, 64, 256}}, // Cross two 64-bit bitmap boundaries.
		{"Chunk64K", 1, true, []int{16, 32, 64, 96, 128, 256}},
	} {
		for _, workers := range tc.workers {
			b.Run(fmt.Sprintf("%s/W%d", tc.name, workers), func(b *testing.B) {
				benchmarkDiskWrite(b, tc.chunks, workers, tc.files)
			})
		}
	}
}

func benchmarkDiskWrite(b *testing.B, chunks, workers int, files bool) {
	ctx := b.Context()
	kv := sharedkv.NewMemSharedKV()
	b.Cleanup(func() { require.NoError(b, kv.Close()) })
	cfg := testBucketConfig(b, storage.TypeWarm)
	cfg.DBConfig = map[string]any{"write_sync_mode": false}
	bucket, err := disk.New(cfg, kv)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, bucket.Close()) })

	const (
		warmup    = 256
		blockSize = 64 << 10
		host      = "h0000.example.org"
	)
	base := object.Metadata{
		Code:        http.StatusOK,
		Headers:     http.Header{"Content-Type": {"application/octet-stream"}, "ETag": {"abc"}},
		BlockSize:   blockSize,
		Size:        uint64(chunks) * blockSize,
		LastRefUnix: 1_700_000_000,
		RespUnix:    1_700_000_000,
		ExpiresAt:   2_000_000_000,
	}
	seed := func(id *object.ID) {
		md := base
		md.ID = id
		// Start HotKey with a complete object and HotMerge130 with an empty bitmap.
		if chunks == 1 {
			md.Chunks.Set(0)
		}
		require.NoError(b, bucket.Store(ctx, &md))
	}
	for i := range warmup {
		seed(object.NewID(fmt.Sprintf("https://warmup.example.org/%d", i)))
	}

	// Give every file a distinct path so concurrent renames never overwrite another write.
	objects := 1
	var data []byte
	var fileLatency []time.Duration
	if files {
		objects = b.N
		data = make([]byte, blockSize)
		for i := range data {
			data[i] = byte(i)
		}
		fileLatency = make([]time.Duration, b.N)
		b.SetBytes(blockSize)
	}
	ids := make([]*object.ID, objects)
	for i := range ids {
		ids[i] = object.NewID(fmt.Sprintf("https://%s/assets/%08d.bin", host, i))
	}
	if !files {
		seed(ids[0])
	}

	// Keep the worker count independent of GOMAXPROCS and exclude goroutine setup.
	latency := make([]time.Duration, b.N)
	var next atomic.Int64
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	ready.Add(workers)
	for range workers {
		done.Go(func() {
			ready.Done()
			<-start
			for {
				i := int(next.Add(1) - 1)
				if i >= b.N {
					return
				}
				id := ids[i%objects]
				then := time.Now()
				if files {
					if err := writeBenchmarkChunk(ctx, bucket, id, data); err != nil {
						b.Error(err)
						return
					}
					fileLatency[i] = time.Since(then)
				}
				md := base // Store merges into the caller's bitmap, so each write needs its own.
				md.ID = id
				md.Chunks.Set(uint32(i % chunks))
				if err := bucket.Store(ctx, &md); err != nil {
					b.Error(err)
					return
				}
				latency[i] = time.Since(then)
			}
		})
	}
	ready.Wait()
	runtime.GC()
	b.ReportAllocs()
	b.ResetTimer()
	close(start)
	done.Wait()
	b.StopTimer()
	if b.Failed() {
		return
	}

	for _, id := range ids {
		stored, err := bucket.Lookup(ctx, id)
		require.NoError(b, err)
		require.NotNil(b, stored)
		want := min(chunks, b.N)
		require.Equal(b, want, stored.Chunks.Count())
		for i := range uint32(want) {
			require.True(b, stored.Chunks.Contains(i), "missing chunk %d", i)
		}
		if files {
			got, err := os.ReadFile(id.WPathSlice(bucket.Path(), 0))
			require.NoError(b, err)
			require.True(b, bytes.Equal(got, data), "wrong chunk data for %s", id)
		}
	}
	require.EqualValues(b, warmup+objects, bucket.Objects())
	count, err := kv.GetCounter(ctx, []byte("if/domain/"+host))
	require.NoError(b, err)
	require.EqualValues(b, objects, count)

	if files {
		var file, store time.Duration
		for i, elapsed := range fileLatency {
			file += elapsed
			store += latency[i] - elapsed
		}
		b.ReportMetric(float64(file)/float64(b.N)/float64(time.Microsecond), "meanFile-us")
		b.ReportMetric(float64(store)/float64(b.N)/float64(time.Microsecond), "meanStore-us")
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "writes/s")
	slices.Sort(latency)
	for _, p := range []int{50, 95, 99} {
		d := latency[(b.N*p-1)/100]
		b.ReportMetric(float64(d)/float64(time.Microsecond), fmt.Sprintf("p%d-us", p))
	}
}

func writeBenchmarkChunk(ctx context.Context, bucket storage.Bucket, id *object.ID, data []byte) error {
	w, _, err := bucket.WriteChunkFile(ctx, id, 0)
	if err != nil {
		return err
	}
	n, err := w.Write(data)
	closeErr := w.Close() // Close commits the temporary file by rename.
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return closeErr
}
