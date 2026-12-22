package disk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/paulbellamy/ratecounter"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/pkg/algorithm/heavykeeper"
	"github.com/omalloc/tavern/pkg/algorithm/lru"
	"github.com/omalloc/tavern/pkg/iobuf"
	"github.com/omalloc/tavern/storage/bucket"
	"github.com/omalloc/tavern/storage/indexdb"
	"github.com/omalloc/tavern/storage/internal/lifecycle"
)

var _ storage.Bucket = (*diskBucket)(nil)

type diskBucket struct {
	opt              *storage.BucketConfig
	path             string
	dbPath           string
	driver           string
	storeType        string
	asyncLoad        bool
	weight           int
	sharedkv         storage.SharedKV
	indexdb          storage.IndexDB
	hasMigration     bool
	migration        storage.Migration
	hkPromote        *heavykeeper.HeavyKeeper
	lastPromoteReset time.Time
	promMu           sync.Mutex
	promoting        map[object.IDHash]bool
	workers          sync.WaitGroup
	writes           lifecycle.Gate
	cache            *lru.Cache[object.IDHash, storage.Mark]
	fileFlag         int
	fileMode         fs.FileMode
	stop             chan struct{}
}

func New(opt *storage.BucketConfig, sharedkv storage.SharedKV) (storage.Bucket, error) {
	bucket := &diskBucket{
		opt:          opt,
		path:         opt.Path,
		dbPath:       opt.DBPath,
		driver:       opt.Driver,
		storeType:    opt.Type,
		asyncLoad:    opt.AsyncLoad,
		hasMigration: opt.Migration != nil && opt.Migration.Enabled,
		weight:       100, // default weight
		sharedkv:     sharedkv,
		cache:        lru.New[object.IDHash, storage.Mark](opt.MaxObjectLimit),
		fileFlag:     os.O_RDONLY,
		fileMode:     fs.FileMode(0o755),
		stop:         make(chan struct{}, 1),
	}

	if opt.Migration != nil && opt.Migration.Enabled {
		// Default width 4096 if not set or small
		width := opt.MaxObjectLimit
		if width < 4096 {
			width = 4096
		}
		bucket.promoting = make(map[object.IDHash]bool)
		bucket.hkPromote = heavykeeper.New(3, width, 0.9)
		bucket.lastPromoteReset = time.Now()
	}

	// hard code of check os.
	if runtime.GOOS == "linux" {
		bucket.fileFlag |= 0o1000000 // O_NOATIME
	}

	bucket.initWorkdir()

	// create indexdb
	db, err := indexdb.Create(opt.DBType, indexdb.NewOption(
		opt.DBPath,
		indexdb.WithType("pebble"),
		indexdb.WithDBConfig(opt.DBConfig),
	))
	if err != nil {
		log.Errorf("failed to create %s(%s) indexdb %v", opt.DBType, opt.DBPath, err)
		return nil, err
	}
	bucket.indexdb = db

	// evict
	bucket.evict()

	// load lru
	bucket.loadLRU()

	return bucket, nil
}

func (d *diskBucket) evict() {
	clog := log.Context(context.Background())

	ch := make(chan lru.Eviction[object.IDHash, storage.Mark], 100)
	d.cache.EvictionChannel = ch

	clog.Debugf("start evict goroutine for %s", d.ID())

	demote := func(migration storage.Migration, evicted lru.Eviction[object.IDHash, storage.Mark]) error {
		md, err := d.indexdb.Get(context.Background(), evicted.Key[:])
		if err != nil {
			return err
		}
		if md == nil || md.ID == nil {
			return fmt.Errorf("metadata not found for demotion")
		}
		log.Debugf("demote %s to %s", d.storeType, md.ID.Key())
		return migration.Demote(context.Background(), md.ID, d)
	}

	discard := func(evicted lru.Eviction[object.IDHash, storage.Mark]) {
		fd := evicted.Key.WPath(d.path)
		clog.Debugf("evict file %s, last-access %d", fd, evicted.Value.LastAccess())
		bucket.Evictions.WithLabelValues(d.ID(), "lru").Inc()
		_ = d.DiscardWithHash(context.Background(), evicted.Key)
	}

	d.workers.Go(func() {
		for {
			select {
			case <-d.stop:
				return
			case evicted := <-ch:
				// expired cachefile Demote to other bucket
				d.promMu.Lock()
				migration := d.migration
				d.promMu.Unlock()
				if migration != nil {
					if err := demote(migration, evicted); err != nil {
						log.Warnf("demote failed: %v", err)
						// fallback to discard
						discard(evicted)
						continue
					}
					bucket.Evictions.WithLabelValues(d.ID(), "demote").Inc()
					continue
				}

				discard(evicted)
			}
		}
	})
}

func (d *diskBucket) loadLRU() {

	load := func(async bool) {
		mdCount, chunkCount := 0, 0
		counter := ratecounter.NewRateCounter(1 * time.Second)
		blockCounter := ratecounter.NewRateCounter(1 * time.Second)
		stop := make(chan struct{}, 1)
		runMode := formatSync(async)

		log.Infof("start %s load metadata from %s", runMode, d.ID())
		go func() {
			tick := time.NewTicker(time.Second)
			for {
				select {
				case <-stop:
					tick.Stop()
					log.Infof("bucket %s %s load metadata(%d/chunk-%d) done. per-second %d(%d)/s", d.ID(), runMode, mdCount, chunkCount, counter.Rate(), blockCounter.Rate())
					return
				case <-tick.C:
					log.Infof("bucket %s %s load metadata(%d/chunk-%d). per-second %d(%d)/s", d.ID(), runMode, mdCount, chunkCount, counter.Rate(), blockCounter.Rate())
				}
			}
		}()

		// iterate all keys
		_ = d.indexdb.Iterate(context.Background(), nil, func(key []byte, meta *object.Metadata) bool {
			if meta != nil {
				mdCount++
				chunkCount += meta.Chunks.Count()
				d.promMu.Lock()
				d.cache.Set(meta.ID.Hash(), storage.NewMark(meta.LastRefUnix, meta.Refs))
				d.promMu.Unlock()

				// store service domains
				// TODO: add Debounce incr
				if u, err1 := url.Parse(meta.ID.Path()); err1 == nil {
					_, _ = d.sharedkv.Incr(context.Background(), []byte(fmt.Sprintf("if/domain/%s", u.Host)), 1)
				}

				// backfill inverted index for directory purge
				_ = d.sharedkv.Set(context.Background(), []byte(fmt.Sprintf("ix/%s/%s", d.ID(), meta.ID.Key())), meta.ID.Bytes())

				counter.Incr(1)
				blockCounter.Incr(int64(meta.Chunks.Count()))
			}
			return true
		})

		stop <- struct{}{}
	}

	if d.asyncLoad {
		d.workers.Go(func() { load(true) })
	} else {
		load(false)
	}
}

// Discard implements storage.Bucket.
func (d *diskBucket) Discard(ctx context.Context, id *object.ID) error {
	md, err := d.indexdb.Get(ctx, id.Bytes())
	if err != nil {
		return err
	}

	return d.discard(ctx, md)
}

// DiscardWithHash implements storage.Bucket.
func (d *diskBucket) DiscardWithHash(ctx context.Context, hash object.IDHash) error {
	id := hash[:]
	wpath := hash.WPath(d.path)

	md, err := d.indexdb.Get(ctx, id)
	if err != nil {
		return err
	}

	if log.Enabled(log.LevelDebug) {
		log.Debugf("discard url=%s hash=%s ", md.ID.Key(), wpath)
	}

	return d.discard(ctx, md)
}

// DiscardWithMessage implements storage.Bucket.
func (d *diskBucket) DiscardWithMessage(ctx context.Context, id *object.ID, msg string) error {
	log.Context(ctx).Infof("discard %s [path=%s] with message %s", id, id.WPath(d.path), msg)
	return d.Discard(ctx, id)
}

// DiscardWithMetadata implements storage.Bucket.
func (d *diskBucket) DiscardWithMetadata(ctx context.Context, meta *object.Metadata) error {
	return d.Discard(ctx, meta.ID)
}

func (d *diskBucket) discard(ctx context.Context, md *object.Metadata) error {
	// 缓存不存在
	if md == nil {
		return os.ErrNotExist
	}

	clog := log.Context(ctx)

	// 先删除 db 中的数据, 避免被其他协程 HIT
	start := time.Now()
	if err := d.indexdb.Delete(ctx, md.ID.Bytes()); err != nil {
		indexdbOperationDuration.With(prometheus.Labels{"op": "delete", "bucket": d.ID()}).Observe(time.Since(start).Seconds())
		return err
	}
	indexdbOperationDuration.With(prometheus.Labels{"op": "delete", "bucket": d.ID()}).Observe(time.Since(start).Seconds())
	d.cache.Remove(md.ID.Hash())
	cacheObjectsGauge.WithLabelValues(d.ID()).Set(float64(d.cache.Len()))

	// 如果缓存为1级，则清除全部子缓存(vary)
	if md.IsVary() && len(md.VirtualKey) > 0 {
		for _, varyKey := range md.VirtualKey {
			oid := object.NewVirtualID(md.ID.Path(), varyKey)
			if strings.EqualFold(oid.HashStr(), md.ID.HashStr()) {
				clog.Warnf("discard %s but level1 id equal level2 id", md.ID.WPath(d.path))
				continue
			}
			// discard leveled cache (vary,chunked)
			_ = d.Discard(ctx, oid)
		}
	}

	// 删除所有 slice 缓存文件
	md.Chunks.Range(func(x uint32) {
		wpath := md.ID.WPathSlice(d.path, x)
		if err := os.Remove(wpath); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Context(ctx).Errorf("failed to remove cached slice file %s: %v", wpath, err)
		}
	})

	// 删除目录倒排索引
	_ = d.sharedkv.Delete(ctx, []byte(fmt.Sprintf("ix/%s/%s", d.ID(), md.ID.Key())))

	if u, err1 := url.Parse(md.ID.Path()); err1 == nil {
		_, _ = d.sharedkv.Decr(ctx, []byte(fmt.Sprintf("if/domain/%s", u.Host)), 1)
	}

	return nil
}

// Exist implements storage.Bucket.
func (d *diskBucket) Exist(ctx context.Context, id []byte) bool {
	return d.indexdb.Exist(ctx, id)
}

// Expired implements storage.Bucket.
func (d *diskBucket) Expired(ctx context.Context, id *object.ID, md *object.Metadata) bool {
	// TODO: check has expired
	return false
}

// Iterate implements storage.Bucket.
func (d *diskBucket) Iterate(ctx context.Context, fn func(*object.Metadata) error) error {
	return d.indexdb.Iterate(ctx, nil, func(key []byte, val *object.Metadata) bool {
		return fn(val) == nil
	})
}

// Lookup implements storage.Bucket.
func (d *diskBucket) Lookup(ctx context.Context, id *object.ID) (*object.Metadata, error) {
	start := time.Now()
	md, err := d.indexdb.Get(ctx, id.Bytes())
	indexdbOperationDuration.With(prometheus.Labels{"op": "get", "bucket": d.ID()}).Observe(time.Since(start).Seconds())
	if err == nil && md != nil {
		d.touch(ctx, id)
	}
	return md, err
}

// Touch implements [storage.Bucket].
func (d *diskBucket) Touch(ctx context.Context, id *object.ID) {
	d.touch(ctx, id)
}

// Remove implements storage.Bucket.
func (d *diskBucket) Remove(ctx context.Context, id *object.ID) error {
	return d.indexdb.Delete(ctx, id.Bytes())
}

// Store implements storage.Bucket.
func (d *diskBucket) Store(ctx context.Context, meta *object.Metadata) error {
	if log.Enabled(log.LevelDebug) {
		clog := log.Context(ctx)

		now := time.Now()
		defer func() {
			cost := time.Since(now)

			clog.Debugf("store metadata %s, cost %s", meta.ID.WPath(d.path), cost)
		}()
	}

	start := time.Now()

	// merge old chunks
	oldmd, _ := d.indexdb.Get(ctx, meta.ID.Bytes())
	if oldmd != nil {
		oldmd.Chunks.Range(func(x uint32) {
			meta.Chunks.Set(x)
		})
	}

	// Readers may still share meta.Headers. Copy only if filtering is needed.
	stored := meta
	for _, key := range [...]string{"X-Protocol", "X-Protocol-Cache", "X-Protocol-Request-Id"} {
		if _, ok := meta.Headers[key]; !ok {
			continue
		}
		if stored == meta {
			snapshot := *meta
			snapshot.Headers = meta.Headers.Clone()
			stored = &snapshot
		}
		stored.Headers.Del(key)
	}

	if err := d.indexdb.Set(ctx, meta.ID.Bytes(), stored); err != nil {
		indexdbOperationDuration.With(prometheus.Labels{"op": "set", "bucket": d.ID()}).Observe(time.Since(start).Seconds())
		return err
	}
	indexdbOperationDuration.With(prometheus.Labels{"op": "set", "bucket": d.ID()}).Observe(time.Since(start).Seconds())

	d.promMu.Lock()
	if !d.cache.Has(meta.ID.Hash()) {
		d.cache.Set(meta.ID.Hash(), storage.NewMark(meta.LastRefUnix, meta.Refs))
	}
	d.promMu.Unlock()
	cacheObjectsGauge.WithLabelValues(d.ID()).Set(float64(d.cache.Len()))

	// 写入域名 counter
	if u, err1 := url.Parse(meta.ID.Path()); err1 == nil {
		if _, err1 = d.sharedkv.Incr(context.Background(), []byte(fmt.Sprintf("if/domain/%s", u.Host)), 1); err1 != nil {
			log.Warnf("save kvstore domain %s failed", u.Host)
		}
	}
	// 写入目录倒排索引
	if err := d.sharedkv.Set(ctx, []byte(fmt.Sprintf("ix/%s/%s", d.ID(), meta.ID.Key())), meta.ID.Bytes()); err != nil {
		// ignore sharedkv error to not affect main storage
		_ = err
	}
	return nil
}

func (d *diskBucket) touch(_ context.Context, id *object.ID) {
	d.promMu.Lock()
	defer d.promMu.Unlock()
	mark := d.cache.Get(id.Hash())
	if mark == nil {
		return
	}
	if mark.LastAccess() <= 0 {
		return
	}

	mark.SetLastAccess(time.Now().Unix())
	mark.SetRefs(mark.Refs() + 1)

	// 如果迁移开启的，则进行计算窗口期是否满足迁移配置
	if d.hasMigration {
		// promote check
		if d.opt.Migration.Promote.Window > 0 && time.Since(d.lastPromoteReset) > d.opt.Migration.Promote.Window {
			d.hkPromote.Clear()
			d.lastPromoteReset = time.Now()
		}
		d.hkPromote.Add(id.Bytes())
		hits := d.hkPromote.Query(id.Bytes())
		migration := d.migration
		if migration != nil && hits >= uint32(d.opt.Migration.Promote.MinHits) && !d.promoting[id.Hash()] {
			d.promoting[id.Hash()] = true
			d.workers.Go(func() {
				if err := migration.Promote(context.Background(), id, d); err != nil {
					log.Warnf("promote %s failed: %v", id.Key(), err)
				} else {
					cacheMigrationTotal.WithLabelValues(d.ID(), "promote").Inc()
				}
				d.promMu.Lock()
				delete(d.promoting, id.Hash())
				d.promMu.Unlock()
			})
		}
	}
}

// HasBad implements storage.Bucket.
func (d *diskBucket) HasBad() bool {
	return false
}

// ID implements storage.Bucket.
func (d *diskBucket) ID() string {
	return d.path
}

// StoreType implements storage.Bucket.
func (d *diskBucket) StoreType() string {
	return d.storeType
}

// Type implements storage.Bucket.
func (d *diskBucket) Type() string {
	return d.driver
}

// UseAllow implements storage.Bucket.
func (d *diskBucket) UseAllow() bool {
	// TODO: check disk usage if the bucket is full, return false
	return true
}

// Weight implements storage.Bucket.
func (d *diskBucket) Weight() int {
	return d.weight
}

// Allow implements storage.Bucket.
func (d *diskBucket) Allow() int {
	panic("unimplemented")
}

// Objects implements storage.Bucket.
func (d *diskBucket) Objects() uint64 {
	return uint64(d.cache.Len())
}

func (d *diskBucket) Path() string {
	return d.path
}

func (d *diskBucket) TopK(k int) []string {
	arr := d.cache.TopK(k)
	ret := make([]string, 0, len(arr))
	for i := range arr {
		md, _ := d.indexdb.Get(context.Background(), arr[i][:])
		d.promMu.Lock()
		mark := d.cache.Peek(arr[i])
		if md != nil && mark != nil {
			ret = append(ret, fmt.Sprintf("%s@@%s@@%d", md.ID.Path(), time.Unix(int64(mark.LastAccess()), 0).Format(time.DateTime), mark.Refs()))
		}
		d.promMu.Unlock()
	}
	return ret
}

// A chunk must finish its rename before the next process opens the index.
type pendingChunk struct {
	io.WriteCloser
	writes *lifecycle.Gate
	once   sync.Once
}

var _ io.WriteCloser = (*pendingChunk)(nil)

func (w *pendingChunk) Close() (err error) {
	w.once.Do(func() {
		defer w.writes.End()
		err = w.WriteCloser.Close()
	})
	return err
}

func (d *diskBucket) WriteChunkFile(ctx context.Context, id *object.ID, index uint32) (io.WriteCloser, string, error) {
	if !d.writes.Begin() {
		return nil, "", os.ErrClosed
	}
	wpath := id.WPathSlice(d.path, index)
	_ = os.MkdirAll(filepath.Dir(wpath), d.fileMode)

	tmpPath := wpath + time.Now().Format(".tmp20060102150405")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_RDWR, d.fileMode)
	if err != nil {
		d.writes.End()
		return nil, wpath, fmt.Errorf("bucket open-file chunk[%d] failed err %w", index, err)
	}

	writer := iobuf.ChunkWriterCloser(f, func() error {
		return os.Rename(tmpPath, wpath)
	})
	return &pendingChunk{WriteCloser: writer, writes: &d.writes}, wpath, nil
}

func (d *diskBucket) ReadChunkFile(ctx context.Context, id *object.ID, index uint32) (storage.File, string, error) {
	wpath := id.WPathSlice(d.path, index)
	f, err := os.OpenFile(wpath, d.fileFlag, d.fileMode)
	return f, wpath, err
}

// Migrate implements [storage.Bucket].
func (d *diskBucket) Migrate(ctx context.Context, id *object.ID, dest storage.Bucket) error {
	md, err := d.indexdb.Get(ctx, id.Bytes())
	if err != nil {
		return err
	}
	// A partial object may fit even when its full Content-Length exceeds the budget.
	if dest.Type() == storage.TypeInMemory && md.BlockSize > 0 && md.HasComplete() && md.Size > uint64(dest.Allow()) {
		return fmt.Errorf("object size %d exceeds memory bucket capacity %d", md.Size, dest.Allow())
	}
	clog := log.Context(ctx)

	var moveErr error
	md.Chunks.Range(func(x uint32) {
		if moveErr != nil {
			return
		}

		rf, _, err1 := d.ReadChunkFile(ctx, id, x)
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
	if err := dest.Store(ctx, md); err != nil {
		clog.Errorf("failed to store metadata in target bucket for %s: %v", id.Key(), err)
		return err
	}

	// 3. Discard locally
	if err := d.discard(ctx, md); err != nil {
		clog.Errorf("failed to discard object %s from source bucket: %v", id.Key(), err)
		return err
	}

	cacheMigrationTotal.WithLabelValues(d.ID(), "demote").Inc()
	return nil
}

// SetMigration implements storage.Bucket.
func (d *diskBucket) SetMigration(migration storage.Migration) error {
	d.promMu.Lock()
	defer d.promMu.Unlock()
	d.migration = migration
	return nil
}

// Close implements storage.Bucket.
func (d *diskBucket) Close() error {
	d.promMu.Lock()
	select {
	case <-d.stop:
	default:
		close(d.stop)
	}
	d.migration = nil
	d.promMu.Unlock()
	d.workers.Wait()
	return d.writes.Close(d.indexdb.Close)
}

func (d *diskBucket) initWorkdir() {
	defer func() {
		if rec := recover(); rec != nil {
			log.Errorf("failed to create directory %s: %v", d.path, rec)
		}
	}()

	if err := os.MkdirAll(d.path, d.fileMode); err != nil && !errors.Is(err, os.ErrExist) {
		log.Errorf("failed to create directory %s: %v", d.path, err)
	}
	if err := os.MkdirAll(d.dbPath, d.fileMode); err != nil && !errors.Is(err, os.ErrExist) {
		log.Errorf("failed to create directory %s: %v", d.path, err)
	}
}

func formatSync(async bool) string {
	if async {
		return "async"
	}
	return "sync"
}

func IDPath(path string, id *object.ID) string {
	hash := id.HashStr()
	return filepath.Join(path, hash[0:1], hash[2:4], hash)
}

func IDPathRandomSuffix(path string) string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return path + "_" + hex.EncodeToString(buf)
}
