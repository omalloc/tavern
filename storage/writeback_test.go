package storage

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
)

func writebackConfig(t *testing.T) *conf.Storage {
	return &conf.Storage{Driver: "native", DBType: "pebble", DBPath: ".indexdb",
		Buckets: []*conf.Bucket{{Path: t.TempDir(), Type: "hot"}, {Path: t.TempDir(), Type: "warm"}},
		Migration: &conf.Migration{Enabled: true, Mode: "writeback",
			Admission: conf.Admission{MinHits: 2, Window: time.Minute, MinRemainingTTL: time.Minute},
			Promote:   conf.Promote{MinHits: 2, Window: time.Minute, MaxConcurrency: 1, Cooldown: new(time.Duration)},
			WriteBack: conf.WriteBack{MaxConcurrency: 1, MaxBytesPerSecond: 1 << 20, PerDiskBytesPerSecond: 1 << 20, PerDiskQueueBytes: 1 << 20, PerDiskQueueItems: 4}}}
}

func openWriteback(t *testing.T, c *conf.Storage) *writebackStorage {
	s, err := New(c, log.DefaultLogger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	w := s.(*writebackStorage)
	// Tests use directories on the host filesystem, which may be above 85%.
	w.acceptReplica = func(v1.Bucket) bool { return true }
	return w
}

func fill(t *testing.T, s *writebackStorage, id *object.ID, data string) *writebackBucket {
	ctx := t.Context()
	b := s.Select(ctx, id).(*writebackBucket)
	_, err := b.Lookup(ctx, id)
	require.ErrorIs(t, err, v1.ErrKeyNotFound)
	md := &object.Metadata{ID: id, Size: uint64(len(data)), BlockSize: 4, ExpiresAt: time.Now().Add(time.Hour).Unix(), LastRefUnix: time.Now().Unix()}
	for i := uint32(0); len(data) > 0; i++ {
		w, _, err := b.WriteChunkFile(ctx, id, i)
		require.NoError(t, err)
		n, err := io.WriteString(w, data[:min(len(data), 4)])
		require.NoError(t, err)
		require.NoError(t, w.Close())
		data = data[n:]
		md.Chunks.Set(i)
	}
	require.NoError(t, b.Store(ctx, md))
	s.OnAccess(b, id)()
	return b
}

func readRecord(t *testing.T, b *writebackBucket, id *object.ID) *replicaRecord {
	t.Helper()
	require.True(t, b.begin())
	defer b.end()
	r, err := b.cat.get(id)
	require.NoError(t, err)
	return r
}

func TestWritebackRoundTrip(t *testing.T) {
	c := writebackConfig(t)
	c.Buckets[0].MaxObjectLimit = 1
	s := openWriteback(t, c)
	ctx := t.Context()
	id := object.NewID("https://example.org/file")
	b := fill(t, s, id, "abcdef")
	r := readRecord(t, b, id)
	require.NotNil(t, r.Hot)
	require.Nil(t, r.Warm)
	require.EqualValues(t, 0, b.warm.Objects())

	s.OnAccess(b, id)()
	require.Eventually(t, func() bool { return readRecord(t, b, id).Warm != nil }, 2*time.Second, time.Millisecond)
	r = readRecord(t, b, id)
	require.NotNil(t, r.Hot)
	other := object.NewID("https://example.org/other")
	fill(t, s, other, "second")
	require.Eventually(t, func() bool { return readRecord(t, b, id).Hot == nil && b.Objects() == 1 }, time.Second, time.Millisecond)
	require.NoError(t, s.PURGE(other.Path(), v1.PurgeControl{Hard: true}))
	require.NoError(t, s.Close())
	s = openWriteback(t, c)
	b = s.Select(ctx, id).(*writebackBucket)
	_, err := b.Lookup(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "warm", b.StoreType())
	f, _, err := b.ReadChunkFile(ctx, id, 1)
	require.NoError(t, err)
	tail, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, "ef", string(tail))
	for range 2 {
		s.OnAccess(b, id)()
	}
	require.Eventually(t, func() bool { return readRecord(t, b, id).Hot != nil }, time.Second, time.Millisecond)
	require.True(t, sameID(r.Warm, readRecord(t, b, id).Warm))
	require.NoError(t, s.PURGE(id.Path(), v1.PurgeControl{Hard: true}))
	for _, d := range s.Buckets() {
		require.Zero(t, d.Objects())
	}
}

func TestWritebackLayout(t *testing.T) {
	raw, err := os.ReadFile("../docs/tavern/storage-writeback-design.md")
	require.NoError(t, err)
	var boot conf.Bootstrap
	_, block, found := strings.Cut(string(raw), "```yaml\n")
	require.True(t, found)
	sample, _, found := strings.Cut(block, "```")
	require.True(t, found)
	require.NoError(t, yaml.Unmarshal([]byte(sample), &boot))
	require.Len(t, boot.Storage.Buckets, 8)
	for _, b := range boot.Storage.Buckets {
		b.Path = t.TempDir()
		b.DBPath = ".indexdb"
	}
	s := openWriteback(t, boot.Storage)
	require.Len(t, s.queues, 6)
	require.Len(t, s.catalog, 2)
	for _, b := range s.Buckets() {
		require.Zero(t, b.Objects())
	}
	require.NoError(t, s.Close())
	require.Equal(t, "empty", s.Select(context.Background(), object.NewID("x")).Type())
}

func TestWritebackConfigurationErrors(t *testing.T) {
	for name, change := range map[string]func(*conf.Storage){
		"disabled":        func(c *conf.Storage) { c.Migration.Enabled = false },
		"unknown":         func(c *conf.Storage) { c.Migration.Mode = "typo" },
		"missing hot":     func(c *conf.Storage) { c.Buckets = c.Buckets[1:] },
		"duplicate path":  func(c *conf.Storage) { c.Buckets[1].Path = c.Buckets[0].Path },
		"duplicate index": func(c *conf.Storage) { c.DBPath = c.Buckets[0].Path },
		"memory":          func(c *conf.Storage) { c.Buckets[0].Driver = "memory" },
		"legacy index": func(c *conf.Storage) {
			c.Buckets[1].DBPath = t.TempDir()
			require.NoError(t, os.WriteFile(c.Buckets[1].DBPath+"/CURRENT", []byte("legacy"), 0600))
		},
		"unbounded":      func(c *conf.Storage) { c.Migration.WriteBack.PerDiskQueueBytes = 0 },
		"missing window": func(c *conf.Storage) { c.Migration.Admission.Window = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := writebackConfig(t)
			change(cfg)
			_, err := New(cfg, log.DefaultLogger)
			require.Error(t, err)
		})
	}
}

func TestWritebackPurge(t *testing.T) {
	c := writebackConfig(t)
	s := openWriteback(t, c)
	ctx := t.Context()
	require.Error(t, s.PURGE("", v1.PurgeControl{Dir: true, Hard: true}))
	root := "https://example.org/path/a"
	a := object.NewVirtualID(root, "gzip")
	b := fill(t, s, a, "abcd")
	r := readRecord(t, b, a)
	refresh := b.ForkFill().(*writebackBucket)
	refresh.AbortFill()
	require.False(t, b.aborted)
	task := replicaTask{id: a, version: r.Version, size: r.Meta.Size, hdd: b.warm.ID(), direction: "writeback"}
	other := object.NewVirtualID(root, "br")
	fill(t, s, other, "br")
	sibling := object.NewID(root + "2")
	fill(t, s, sibling, "xyz")
	require.NoError(t, s.PURGE(root, v1.PurgeControl{MarkExpired: true}))
	for _, id := range []*object.ID{a, other} {
		md, err := s.Select(ctx, id).Lookup(ctx, id)
		require.NoError(t, err)
		require.Less(t, md.ExpiresAt, time.Now().Unix())
	}
	require.ErrorIs(t, s.copyReplica(s.queues[task.hdd], task), errSuperseded)
	require.ErrorIs(t, b.Store(ctx, r.Meta), errSuperseded)
	require.NoError(t, s.PURGE(root, v1.PurgeControl{Hard: true}))
	require.True(t, s.Select(ctx, sibling).Exist(ctx, sibling.Bytes()))
	pending := object.NewID(root + "3")
	first := s.Select(ctx, pending)
	w, _, err := first.WriteChunkFile(ctx, pending, 0)
	require.NoError(t, err)
	require.NoError(t, s.PURGE("https://example.org/path/", v1.PurgeControl{Hard: true, Dir: true}))
	require.ErrorIs(t, w.Close(), errSuperseded)
	require.ErrorIs(t, first.Store(ctx, &object.Metadata{ID: pending}), errSuperseded)
	require.NoError(t, s.Close())
	s = openWriteback(t, c)
	for _, id := range []*object.ID{a, other, sibling, pending} {
		_, err := s.Select(ctx, id).Lookup(ctx, id)
		require.ErrorIs(t, err, v1.ErrKeyNotFound)
	}
}

func TestWritebackLimits(t *testing.T) {
	c := writebackConfig(t)
	w := c.Migration.WriteBack
	w.PerDiskQueueBytes = 9
	w.PerDiskQueueItems = 2
	q := newReplicaQueue(w)
	a := replicaTask{size: 5, version: "a"}
	q.offer(a)
	q.offer(a)
	running := <-q.jobs
	q.offer(replicaTask{size: 5, version: "b"})
	require.Empty(t, q.jobs)
	q.offer(replicaTask{size: 3, version: "c"})
	q.offer(replicaTask{size: 1, version: "d"})
	require.Len(t, q.jobs, 1)
	require.EqualValues(t, 8, q.bytes)
	q.finish(running, "success")
	q.finish(<-q.jobs, "success")
	require.Zero(t, q.bytes)
	require.Empty(t, q.pending)

	s := openWriteback(t, c)
	id := object.NewID("https://example.org/high-water")
	b := fill(t, s, id, "abc")
	r := readRecord(t, b, id)
	s.acceptReplica = func(v1.Bucket) bool { return false }
	err := s.copyReplica(s.queues[b.warm.ID()], replicaTask{id: id, version: r.Version, size: 3})
	require.ErrorIs(t, err, os.ErrClosed)
	require.Nil(t, readRecord(t, b, id).Warm)
	require.EqualValues(t, 1, b.Objects())
}

func TestWritebackCancellation(t *testing.T) {
	c := writebackConfig(t)
	c.Migration.WriteBack.PerDiskBytesPerSecond = 1
	s := openWriteback(t, c)
	id := object.NewID("https://example.org/cancel")
	b := fill(t, s, id, "abcdefgh")
	s.OnAccess(b, id)()
	q := s.queues[b.warm.ID()]
	require.Eventually(t, func() bool { return q.limit.Tokens() < 1 }, time.Second, time.Millisecond)
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("shutdown blocked in rate limiter")
	}
	require.Zero(t, q.bytes)
	require.Empty(t, q.pending)
}

func TestWarmColdAdmission(t *testing.T) {
	for _, mode := range []string{"enforce", "shadow"} {
		t.Run(mode, func(t *testing.T) {
			cfg := writebackConfig(t)
			cfg.Buckets[0].Type = "warm"
			cfg.Buckets[0].MaxObjectLimit = 1
			cfg.Buckets[1].Type = "cold"
			cfg.Migration.Mode = ""
			cfg.Migration.Admission.Mode = mode
			cfg.Migration.WriteBack = conf.WriteBack{}
			cfg.Migration.Demote.PerDiskBytesPerSecond = 1024
			m, err := NewMigrator(cfg, log.DefaultLogger)
			require.NoError(t, err)
			defer m.Close()
			first := object.NewID("https://example.org/first")
			ctx := t.Context()
			warm := m.Select(ctx, first)
			cold := m.SelectLayer(ctx, first, "cold")
			put := func(id *object.ID) {
				md := &object.Metadata{ID: id, Size: 4, BlockSize: 4, ExpiresAt: time.Now().Add(time.Hour).Unix(), LastRefUnix: time.Now().Unix()}
				w, _, err := warm.WriteChunkFile(ctx, id, 0)
				require.NoError(t, err)
				_, err = io.WriteString(w, "abcd")
				require.NoError(t, err)
				require.NoError(t, w.Close())
				md.Chunks.Set(0)
				require.NoError(t, warm.Store(ctx, md))
			}
			put(first)
			observe := m.(v1.AccessObserver)
			observe.OnAccess(warm, first)()
			second := object.NewID("https://example.org/second")
			put(second)
			require.Eventually(t, func() bool { return warm.Objects() == 1 }, time.Second, time.Millisecond)
			require.Equal(t, mode == "shadow", cold.Exist(ctx, first.Bytes()))
			for range 2 {
				observe.OnAccess(warm, second)()
			}
			put(object.NewID("https://example.org/third"))
			require.Eventually(t, func() bool { return cold.Exist(ctx, second.Bytes()) }, time.Second, time.Millisecond)
		})
	}
}

func TestWritebackRangeVersions(t *testing.T) {
	s := openWriteback(t, writebackConfig(t))
	ctx := t.Context()
	id := object.NewID("https://example.org/video")
	put := func(index uint32, tag, body string) *replicaRecord {
		b := s.route(ctx, id)
		_, err := b.Lookup(ctx, id)
		if err != nil {
			require.ErrorIs(t, err, v1.ErrKeyNotFound)
		}
		w, _, err := b.WriteChunkFile(ctx, id, index)
		require.NoError(t, err)
		_, err = io.WriteString(w, body)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		m := &object.Metadata{ID: id, Size: 8, BlockSize: 4, Headers: http.Header{"Etag": {tag}}, ExpiresAt: time.Now().Add(time.Hour).Unix()}
		m.Chunks.Set(index)
		require.NoError(t, b.Store(ctx, m))
		return readRecord(t, b, id)
	}
	require.False(t, put(1, `"v1"`, "efgh").Meta.HasComplete())
	r := put(0, `"v1"`, "abcd")
	require.True(t, r.Meta.HasComplete())
	b := s.route(ctx, id)
	f, _, err := b.ReadChunkFile(ctx, id, 1)
	require.NoError(t, err)
	data, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, "efgh", string(data))
	require.False(t, put(0, `"v2"`, "ABCD").Meta.HasComplete())
	require.False(t, put(1, `W/"v2"`, "EFGH").Meta.HasComplete())
	require.False(t, put(0, `W/"v2"`, "XXXX").Meta.HasComplete())
}

func TestWritebackPurgeDuringCopy(t *testing.T) {
	c := writebackConfig(t)
	s := openWriteback(t, c)
	id := object.NewID("https://example.org/race")
	b := fill(t, s, id, "v001")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.acceptReplica = func(v1.Bucket) bool {
		once.Do(func() {
			close(started)
			select {
			case <-release:
			case <-s.ctx.Done():
			}
		})
		return true
	}
	s.OnAccess(b, id)()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("no copy")
	}
	require.NoError(t, s.PURGE(id.Path(), v1.PurgeControl{Hard: true}))
	fresh := fill(t, s, id, "v002")
	close(release)
	q := s.queues[b.warm.ID()]
	require.Eventually(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.pending) == 0 }, time.Second, time.Millisecond)
	require.Nil(t, readRecord(t, fresh, id).Warm)
	f, _, err := fresh.ReadChunkFile(t.Context(), id, 0)
	require.NoError(t, err)
	data, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, "v002", string(data))
}

func TestWritebackAdmission(t *testing.T) {
	a := conf.Admission{MinHits: 2, Window: time.Minute, MinRemainingTTL: 10 * time.Minute}
	m := &object.Metadata{Size: 1, BlockSize: 4, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.Equal(t, "incomplete", admissionResult(m, a, 3))
	m.Chunks.Set(0)
	require.Equal(t, "frequency", admissionResult(m, a, 1))
	require.Equal(t, "accepted", admissionResult(m, a, 2))
	m.ExpiresAt = time.Now().Add(time.Minute).Unix()
	require.Equal(t, "ttl", admissionResult(m, a, 20))
	w := newAccessWindow(time.Minute)
	require.Equal(t, 1, w.hits([]byte("a"), true))
	w.reset = time.Now().Add(-time.Second)
	require.Zero(t, w.hits([]byte("a"), false))
}
