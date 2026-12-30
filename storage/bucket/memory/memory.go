package memory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/pkg/algorithm/lru"
	"github.com/omalloc/tavern/storage/bucket"
	"github.com/omalloc/tavern/storage/indexdb"
)

var _ storage.Bucket = (*memoryBucket)(nil)
var _ storage.MigrationTarget = (*memoryBucket)(nil)

type chunk struct {
	data []byte
}

type entry struct {
	mark   storage.Mark
	stored bool
	chunks map[uint32]*chunk
	size   uint64
}

type memoryBucket struct {
	id        string
	path      string
	dbPath    string
	driver    string
	storeType string
	weight    int
	sharedkv  storage.SharedKV
	indexdb   storage.IndexDB
	migration storage.Migration

	// Serialize admissions, but let demotion read and discard the victim.
	admit    sync.Mutex
	mu       sync.RWMutex
	cache    *lru.Cache[object.IDHash, entry]
	incoming map[object.IDHash]struct{}
	limit    int
	maxSize  uint64
	used     uint64 // bytes in cached chunks, including those awaiting Store
	reserved uint64 // private buffers still being filled by disk migrations
	objects  uint64
	closed   bool
}

func New(opt *storage.BucketConfig, sharedkv storage.SharedKV) (storage.Bucket, error) {
	mb := &memoryBucket{
		id:        opt.Path,
		path:      "/",
		driver:    opt.Driver,
		dbPath:    storage.TypeInMemory,
		storeType: opt.Type,
		weight:    opt.SelectionWeight(),
		sharedkv:  sharedkv,
		// Evict synchronously before inserting, including chunks written before Store.
		cache:    lru.New[object.IDHash, entry](0),
		incoming: make(map[object.IDHash]struct{}),
		limit:    opt.MaxObjectLimit,
		maxSize:  opt.MaxSizeBytes,
	}
	// Keep the default ID while giving named buckets distinct positions on the ring.
	if mb.id == "" || mb.id == "inmemory" {
		mb.id = mb.path
	}
	if mb.maxSize == 0 {
		mb.maxSize = 100 << 20
	}

	// create indexdb only in-memory
	db, err := indexdb.Create("pebble", indexdb.NewOption(mb.dbPath, indexdb.WithType("pebble")))
	if err != nil {
		log.Errorf("failed to create %s indexdb %v", opt.DBType, err)
		return nil, err
	}
	mb.indexdb = db
	return mb, nil
}

// Allow implements [storage.Bucket].
func (m *memoryBucket) Allow() int {
	return int(m.maxSize)
}

// Close implements [storage.Bucket].
func (m *memoryBucket) Close() error {
	m.admit.Lock()
	defer m.admit.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}

	m.closed = true
	m.cache.Purge()
	m.used, m.objects = 0, 0
	return m.indexdb.Close()
}

// Discard implements [storage.Bucket].
func (m *memoryBucket) Discard(ctx context.Context, id *object.ID) error {
	return m.DiscardWithHash(ctx, id.Hash())
}

func (m *memoryBucket) discard(ctx context.Context, hash object.IDHash) error {
	e := m.cache.Peek(hash)
	if e == nil {
		return storage.ErrKeyNotFound
	}
	if !e.stored {
		m.remove(hash, e)
		return nil
	}
	md, err := m.indexdb.Get(ctx, hash[:])
	if err != nil {
		return err
	}
	if err := m.indexdb.Delete(ctx, hash[:]); err != nil {
		return err
	}
	m.remove(hash, e)

	// 如果缓存为1级，则清除全部子缓存(vary)
	if md.IsVary() && len(md.VirtualKey) > 0 {
		for _, varyKey := range md.VirtualKey {
			oid := object.NewVirtualID(md.ID.Path(), varyKey)
			if strings.EqualFold(oid.HashStr(), md.ID.HashStr()) {
				log.Context(ctx).Warnf("discard %s but level1 id equal level2 id", md.ID.WPath(m.path))
				continue
			}
			// Evicting a Vary parent must not evict an incoming variant.
			if _, protected := m.incoming[oid.Hash()]; protected {
				continue
			}
			_ = m.discard(ctx, oid.Hash())
		}
	}

	// 删除目录倒排索引
	_ = m.sharedkv.Delete(ctx, []byte(fmt.Sprintf("ix/%s/%s", m.ID(), md.ID.Key())))

	if u, err1 := url.Parse(md.ID.Path()); err1 == nil {
		_, _ = m.sharedkv.Decr(ctx, []byte(fmt.Sprintf("if/domain/%s", u.Host)), 1)
	}

	return nil
}

// DiscardWithHash implements [storage.Bucket].
func (m *memoryBucket) DiscardWithHash(ctx context.Context, hash object.IDHash) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.discard(ctx, hash)
}

func (m *memoryBucket) remove(hash object.IDHash, e *entry) {
	m.cache.Remove(hash)
	m.used -= e.size
	if e.stored {
		m.objects--
	}
}

// DiscardWithMessage implements [storage.Bucket].
func (m *memoryBucket) DiscardWithMessage(ctx context.Context, id *object.ID, msg string) error {
	log.Context(ctx).Infof("discard %s [path=%s] with message %s", id, id.WPath(m.path), msg)
	return m.Discard(ctx, id)
}

// DiscardWithMetadata implements [storage.Bucket].
func (m *memoryBucket) DiscardWithMetadata(ctx context.Context, meta *object.Metadata) error {
	return m.Discard(ctx, meta.ID)
}

// Exist implements [storage.Bucket].
func (m *memoryBucket) Exist(ctx context.Context, id []byte) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e := m.cache.Peek(object.IDHash(id))
	return e != nil && e.stored
}

func (m *memoryBucket) Objects() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.objects
}

// Expired implements [storage.Bucket].
func (m *memoryBucket) Expired(ctx context.Context, id *object.ID, md *object.Metadata) bool {
	panic("unimplemented")
}

// HasBad implements [storage.Bucket].
func (m *memoryBucket) HasBad() bool {
	return false
}

// ID implements [storage.Bucket].
func (m *memoryBucket) ID() string {
	return m.id
}

// Iterate implements [storage.Bucket].
func (m *memoryBucket) Iterate(ctx context.Context, fn func(*object.Metadata) error) error {
	return m.indexdb.Iterate(ctx, nil, func(key []byte, val *object.Metadata) bool {
		return fn(val) == nil
	})
}

// Lookup implements [storage.Bucket].
func (m *memoryBucket) Lookup(ctx context.Context, id *object.ID) (*object.Metadata, error) {
	md, err := m.indexdb.Get(ctx, id.Bytes())
	return md, err
}

// Touch implements [storage.Bucket].
func (m *memoryBucket) Touch(ctx context.Context, id *object.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.cache.Get(id.Hash())
	if e == nil || e.mark.LastAccess() == 0 {
		return
	}
	e.mark.SetLastAccess(time.Now().Unix())
	e.mark.SetRefs(e.mark.Refs() + 1)
}

// Path implements [storage.Bucket].
func (m *memoryBucket) Path() string {
	return m.path
}

// TopK implements [storage.Bucket].
func (m *memoryBucket) TopK(k int) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	arr := m.cache.TopK(k)
	ret := make([]string, 0, len(arr))
	for i := range arr {
		mark := m.cache.Peek(arr[i]).mark
		md, _ := m.indexdb.Get(context.Background(), arr[i][:])
		if md != nil {
			ret = append(ret, fmt.Sprintf("%s@@%s@@%d", md.ID.Path(), time.Unix(int64(mark.LastAccess()), 0).Format(time.DateTime), mark.Refs()))
		}
	}
	return ret
}

// Remove implements [storage.Bucket].
func (m *memoryBucket) Remove(ctx context.Context, id *object.ID) error {
	return nil
}

// Store implements [storage.Bucket].
func (m *memoryBucket) Store(ctx context.Context, meta *object.Metadata) error {
	if log.Enabled(log.LevelDebug) {
		clog := log.Context(ctx)

		now := time.Now()
		defer func() {
			cost := time.Since(now)

			clog.Debugf("store metadata %s, cost %s", meta.ID.WPath(m.path), cost)
		}()
	}

	m.admit.Lock()
	defer m.admit.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	hash := meta.ID.Hash()
	var missing bool
	var count int
	e := m.cache.Peek(hash)
	meta.Chunks.Range(func(i uint32) {
		count++
		if e == nil || e.chunks[i] == nil {
			missing = true
		}
	})
	if missing {
		if e != nil && !e.stored {
			m.remove(hash, e)
		}
		return os.ErrNotExist
	}
	if err := m.makeRoom(ctx, hash, 0); err != nil {
		return err
	}
	// Independent range fills can commit snapshots taken before a sibling
	// finished. The chunk map also contains uncommitted writes, so only
	// recover bits from the last successful Store under the same lock.
	if e != nil && e.stored && !meta.IsVary() && count < len(e.chunks) {
		prev, err := m.indexdb.Get(ctx, hash[:])
		if err != nil {
			return err
		}
		if sameRepresentation(prev, meta) {
			merged := *meta
			merged.Chunks = prev.Chunks
			if len(meta.Chunks) != 0 {
				merged.Chunks.Or(meta.Chunks)
			}
			meta = &merged
		}
	}
	if err := m.indexdb.Set(ctx, meta.ID.Bytes(), meta); err != nil {
		return err
	}
	e = m.entry(hash)
	e.mark = storage.NewMark(meta.LastRefUnix, meta.Refs)
	if e.stored {
		return nil
	}
	e.stored = true
	m.objects++

	// save domains counter
	if u, err1 := url.Parse(meta.ID.Path()); err1 == nil {
		if _, err1 = m.sharedkv.Incr(context.Background(), []byte(fmt.Sprintf("if/domain/%s", u.Host)), 1); err1 != nil {
			log.Warnf("save kvstore domain %s failed", u.Host)
		}
	}
	// save directory tree index
	if err := m.sharedkv.Set(ctx, []byte(fmt.Sprintf("ix/%s/%s", m.ID(), meta.ID.Key())), meta.ID.Bytes()); err != nil {
		// ignore sharedkv error to not affect main storage
		_ = err
	}

	return nil
}

func sameRepresentation(a, b *object.Metadata) bool {
	return a.Size == b.Size && a.BlockSize == b.BlockSize && a.Flags == b.Flags &&
		a.Headers.Get("ETag") == b.Headers.Get("ETag") &&
		a.Headers.Get("Last-Modified") == b.Headers.Get("Last-Modified")
}

func (m *memoryBucket) entry(hash object.IDHash) *entry {
	if e := m.cache.Peek(hash); e != nil {
		return e
	}
	m.cache.Set(hash, entry{chunks: make(map[uint32]*chunk)})
	return m.cache.Peek(hash)
}

// BeginMigration protects the whole copy, including gaps between writers and
// the interval between committing metadata and removing the source copy.
func (m *memoryBucket) BeginMigration(id *object.ID) (func(), error) {
	hash := id.Hash()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, os.ErrClosed
	}
	if _, busy := m.incoming[hash]; busy || m.cache.Has(hash) {
		return nil, os.ErrExist
	}
	m.incoming[hash] = struct{}{}
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.incoming, hash)
		// A failed read, write or Store may have left partial chunks.
		if e := m.cache.Peek(hash); e != nil && !e.stored {
			m.remove(hash, e)
		}
	}, nil
}

// Called with admit and mu held. Never wait for disk I/O under mu.
func (m *memoryBucket) makeRoom(ctx context.Context, hash object.IDHash, extra uint64) error {
	if m.closed {
		return os.ErrClosed
	}
	for extra > m.maxSize-m.used-m.reserved || (m.limit > 0 && m.cache.Len() >= m.limit && !m.cache.Has(hash)) {
		key, ok := m.cache.LeastUsedIf(func(key object.IDHash) bool {
			_, protected := m.incoming[key]
			return key != hash && !protected
		})
		if !ok {
			return io.ErrShortWrite
		}
		if m.migration != nil && m.cache.Peek(key).stored {
			md, err := m.indexdb.Get(ctx, key[:])
			if err != nil {
				return err
			}
			m.mu.Unlock()
			err = m.migration.Demote(ctx, md.ID, m)
			m.mu.Lock()
			if err != nil {
				log.Context(ctx).Warnf("demote %s failed: %v", md.ID.Key(), err)
			}
		}
		if victim := m.cache.Peek(key); victim != nil {
			reason := "object_limit"
			if extra > m.maxSize-m.used-m.reserved {
				reason = "size_limit"
			}
			if err := m.discard(ctx, key); err != nil {
				return err
			}
			if victim.stored {
				bucket.Evictions.WithLabelValues(m.ID(), reason).Inc()
			}
		}
	}
	return nil
}

type chunkWriter struct {
	ctx    context.Context
	bucket *memoryBucket
	hash   object.IDHash
	index  uint32
	chunk  *chunk
}

var _ io.WriteCloser = (*chunkWriter)(nil)

func (w *chunkWriter) Write(p []byte) (int, error) {
	m := w.bucket
	if m == nil {
		return 0, os.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}
	m.admit.Lock()
	defer m.admit.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	e := m.cache.Peek(w.hash)
	var current *chunk
	var size uint64
	if e != nil {
		current, size = e.chunks[w.index], e.size
	}
	// A rewrite replaces the entire chunk. A stale writer cannot append to it.
	if w.chunk != nil && current != w.chunk {
		return 0, os.ErrNotExist
	}
	var old uint64
	if current != nil {
		old = uint64(len(current.data))
	}
	if w.chunk == nil {
		w.chunk = &chunk{}
	}
	total := uint64(len(w.chunk.data)) + uint64(len(p))
	if total > m.maxSize || size-old > m.maxSize-total {
		if e != nil && !e.stored {
			m.remove(w.hash, e)
		}
		return 0, fmt.Errorf("memory bucket capacity %d exceeded: %w", m.maxSize, io.ErrShortWrite)
	}
	if err := m.makeRoom(w.ctx, w.hash, max(total, old)-old); err != nil {
		return 0, err
	}
	if e != nil && m.cache.Peek(w.hash) != e {
		return 0, os.ErrNotExist
	}
	e = m.entry(w.hash)
	w.chunk.data = append(w.chunk.data, p...)
	e.chunks[w.index] = w.chunk
	e.size = e.size - old + total
	m.used = m.used - old + total
	return len(p), nil
}

func (w *chunkWriter) Close() error {
	*w = chunkWriter{}
	return nil
}

func (m *memoryBucket) WriteChunkFile(ctx context.Context, id *object.ID, index uint32) (io.WriteCloser, string, error) {
	return &chunkWriter{ctx: ctx, bucket: m, hash: id.Hash(), index: index}, id.WPathSlice(m.path, index), nil
}

func (m *memoryBucket) ReadChunkFile(_ context.Context, id *object.ID, index uint32) (storage.File, string, error) {
	wpath := id.WPathSlice(m.path, index)
	m.mu.RLock()
	defer m.mu.RUnlock()
	e := m.cache.Peek(id.Hash())
	if e == nil || e.chunks[index] == nil {
		return nil, wpath, os.ErrNotExist
	}
	return storage.WrapVFSFile(vfs.NewMemFile(e.chunks[index].data)), wpath, nil
}

// Migrate implements [storage.Bucket].
func (m *memoryBucket) Migrate(ctx context.Context, id *object.ID, dest storage.Bucket) error {
	md, err := m.indexdb.Get(ctx, id.Bytes())
	if err != nil {
		return err
	}
	release, err := storage.BeginMigration(dest, id)
	if err != nil {
		return err
	}
	defer release()
	clog := log.Context(ctx)

	var moveErr error
	md.Chunks.Range(func(x uint32) {
		if moveErr != nil {
			return
		}

		rf, _, err1 := m.ReadChunkFile(ctx, id, x)
		if err1 != nil {
			moveErr = err1
			return
		}
		defer rf.Close()

		wf, _, err2 := dest.WriteChunkFile(ctx, id, x)
		if err2 != nil {
			moveErr = err2
			return
		}
		_, copyErr := io.Copy(wf, rf)
		moveErr = errors.Join(copyErr, wf.Close())
	})

	if moveErr != nil {
		clog.Errorf("failed to move object %s chunks: %v", id.Key(), moveErr)
		return moveErr
	}

	// 2. Store metadata in target
	if err := bucket.StoreMigrated(ctx, m, dest, md); err != nil {
		clog.Errorf("failed to store metadata in target bucket for %s: %v", id.Key(), err)
		return err
	}

	// 3. Discard locally
	if err := m.Discard(ctx, id); err != nil {
		clog.Errorf("failed to discard object %s from source bucket: %v", id.Key(), err)
		return err
	}

	return nil
}

// SetMigration implements [storage.Bucket].
func (m *memoryBucket) SetMigration(migration storage.Migration) error {
	m.admit.Lock()
	defer m.admit.Unlock()
	m.migration = migration
	return nil
}

// StoreType implements [storage.Bucket].
func (m *memoryBucket) StoreType() string {
	return m.storeType
}

// Type implements [storage.Bucket].
func (m *memoryBucket) Type() string {
	return m.driver
}

// UseAllow implements [storage.Bucket].
func (m *memoryBucket) UseAllow() bool {
	return true
}

// Weight implements [storage.Bucket].
func (m *memoryBucket) Weight() int {
	return m.weight
}
