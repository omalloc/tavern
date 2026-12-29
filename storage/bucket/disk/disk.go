package disk

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kelindar/bitmap"
	"github.com/paulbellamy/ratecounter"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"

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

const (
	// Three rows of 16-byte counters use at most 12 MiB per source bucket.
	maxPromotionWidth      = 1 << 18
	maxPromotionsPerBucket = 2
	maxCooldownEntries     = 1 << 16
	// Limit retained memory for sparse objects.
	maxMutationWords = 64 // 4,096 chunks
)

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
	migration        storage.Migration
	demoteLimit      *rate.Limiter
	evictionCtx      context.Context
	stopEviction     context.CancelFunc
	hkPromote        *heavykeeper.HeavyKeeper
	lastPromoteReset time.Time
	promMu           sync.Mutex
	promoting        map[object.IDHash]bool
	cooldowns        *lru.Cache[object.IDHash, time.Time]
	workers          sync.WaitGroup
	writes           lifecycle.Gate
	cache            objectIndex
	fileFlag         int
	fileMode         fs.FileMode
	stop             chan struct{}
	checkLimit       chan struct{}
	paused           atomic.Bool
	reclaiming       atomic.Bool
	retryCounters    atomic.Bool
	evictReplica     func(storage.Bucket, *object.ID) error
	// Keep same-object index commits and counter updates ordered without blocking hits.
	mutations [256]mutation
}

// Consecutive fills of one object can merge against the last committed bitmap.
type mutation struct {
	sync.Mutex
	key     object.IDHash
	chunks  bitmap.Bitmap
	pending map[string]int // Unapplied domain deltas, allocated only on SharedKV errors.
}

func New(opt *storage.BucketConfig, sharedkv storage.SharedKV) (storage.Bucket, error) {
	return openBucket(opt, sharedkv, false)
}

// OpenReplica defers eviction until the catalog is available.
func OpenReplica(opt *storage.BucketConfig, sharedkv storage.SharedKV) (storage.Bucket, error) {
	return openBucket(opt, sharedkv, true)
}

func openBucket(opt *storage.BucketConfig, sharedkv storage.SharedKV, replica bool) (storage.Bucket, error) {
	bucket := &diskBucket{
		opt:        opt,
		path:       opt.Path,
		dbPath:     opt.DBPath,
		driver:     opt.Driver,
		storeType:  opt.Type,
		asyncLoad:  opt.AsyncLoad,
		weight:     100, // default weight
		sharedkv:   sharedkv,
		cache:      lru.New[object.IDHash, storage.Mark](0),
		checkLimit: make(chan struct{}, 1),
		fileFlag:   os.O_RDONLY,
		fileMode:   fs.FileMode(0o755),
		stop:       make(chan struct{}, 1),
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

	if m := opt.Migration; m != nil && m.Enabled && m.Demote.PerDiskBytesPerSecond > 0 {
		n := m.Demote.PerDiskBytesPerSecond
		bucket.demoteLimit = rate.NewLimiter(rate.Limit(n), min(n, 32<<10))
	}
	bucket.evictionCtx, bucket.stopEviction = context.WithCancel(context.Background())
	if replica && opt.Type == storage.TypeHot {
		total, err := volumeSize(opt.Path)
		if err != nil {
			_ = bucket.Close()
			return nil, err
		}
		bucket.cache = newSegments(total)
	}

	bucket.loadLRU()
	if !replica {
		bucket.startEviction(diskPercent)
	}

	return bucket, nil
}

func (d *diskBucket) loadLRU() {

	load := func(async bool) {
		var mdCount, chunkCount atomic.Int64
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
					log.Infof("bucket %s %s load metadata(%d/chunk-%d) done. per-second %d(%d)/s", d.ID(), runMode, mdCount.Load(), chunkCount.Load(), counter.Rate(), blockCounter.Rate())
					return
				case <-tick.C:
					log.Infof("bucket %s %s load metadata(%d/chunk-%d). per-second %d(%d)/s", d.ID(), runMode, mdCount.Load(), chunkCount.Load(), counter.Rate(), blockCounter.Rate())
				}
			}
		}()

		ctx := context.Background()
		_ = d.indexdb.Iterate(ctx, nil, func(key []byte, meta *object.Metadata) bool {
			if async && meta != nil {
				// The iterator may still see a deleted or replaced object.
				m := &d.mutations[meta.ID.Hash()[0]]
				m.Lock()
				defer m.Unlock()
				var err error
				meta, err = d.indexdb.Get(ctx, key)
				if err != nil {
					if !errors.Is(err, storage.ErrKeyNotFound) {
						log.Context(ctx).Warnf("reload metadata %x: %v", key, err)
					}
					return true
				}
			}
			if meta != nil {
				mdCount.Add(1)
				chunkCount.Add(int64(meta.Chunks.Count()))
				d.track(meta, false)
				d.checkObjectLimit()
				// Restore without evicting the entire former protected set at startup.
				if s, ok := d.cache.(*segments); ok && s.overLimit() {
					s.Get(meta.ID.Hash())
				}

				// backfill inverted index for directory purge
				_ = d.sharedkv.Set(ctx, []byte("ix/"+d.ID()+"/"+meta.ID.Key()), meta.ID.Bytes())

				counter.Incr(1)
				blockCounter.Incr(int64(meta.Chunks.Count()))
			}
			return true
		})

		cacheObjectsGauge.WithLabelValues(d.ID()).Set(float64(d.cache.Len()))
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
	if err := d.Remove(ctx, md.ID); err != nil {
		return err
	}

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
	return md, err
}

// Remove implements storage.Bucket.
func (d *diskBucket) Remove(ctx context.Context, id *object.ID) error {
	key := id.Hash()
	ix := []byte("ix/" + d.ID() + "/" + id.Key())
	u, parseErr := url.Parse(id.Path())
	m := &d.mutations[key[0]]
	var elapsed time.Duration
	var removed bool
	m.Lock()
	defer func() {
		m.Unlock()
		indexdbOperationDuration.WithLabelValues("delete", d.ID()).Observe(elapsed.Seconds())
		if removed {
			cacheObjectsGauge.WithLabelValues(d.ID()).Set(float64(d.cache.Len()))
		}
	}()

	start := time.Now()
	err := d.indexdb.Delete(ctx, id.Bytes())
	elapsed = time.Since(start)
	if err != nil {
		return err
	}
	if m.key == key {
		m.chunks = nil
	}
	removed = d.untrack(key)
	if parseErr == nil {
		if removed {
			d.adjustDomain(m, u.Host, -1)
		} else if m.pending != nil {
			d.adjustDomain(m, u.Host, 0)
		}
	}
	_ = d.sharedkv.Delete(ctx, ix)
	return nil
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

	// Allow metadata commits for chunks already written before the pause.
	if d.paused.Load() && meta.Chunks.Count() == 0 {
		return os.ErrClosed
	}

	// Readers may still share meta.Headers. Copy only if filtering is needed.
	var filtered http.Header
	for _, key := range [...]string{"X-Protocol", "X-Protocol-Cache", "X-Protocol-Request-Id"} {
		if _, ok := meta.Headers[key]; !ok {
			continue
		}
		if filtered == nil {
			filtered = meta.Headers.Clone()
		}
		filtered.Del(key)
	}

	demoted := bucket.IsDemotion(ctx)
	id := meta.ID
	key := id.Hash()
	m := &d.mutations[key[0]]
	var elapsed time.Duration
	var added bool
	m.Lock()
	defer func() {
		m.Unlock()
		indexdbOperationDuration.WithLabelValues("set", d.ID()).Observe(elapsed.Seconds())
		if added {
			cacheObjectsGauge.WithLabelValues(d.ID()).Set(float64(d.cache.Len()))
			d.checkObjectLimit()
		}
	}()

	start := time.Now()
	cached := m.key == key && len(m.chunks) != 0
	if cached {
		meta.Chunks.Or(m.chunks)
	} else {
		old, err := d.indexdb.Get(ctx, id.Bytes())
		if err != nil && !errors.Is(err, storage.ErrKeyNotFound) {
			elapsed = time.Since(start)
			return err
		}
		if err == nil && old != nil && len(old.Chunks) != 0 {
			meta.Chunks.Or(old.Chunks)
		}
	}
	stored := meta
	if filtered != nil {
		snapshot := *meta
		snapshot.Headers = filtered
		stored = &snapshot
	}
	err := d.indexdb.Set(ctx, id.Bytes(), stored)
	elapsed = time.Since(start)
	if err != nil {
		return err
	}
	added = d.track(meta, demoted)
	// The reverse index is immutable until removal. Retry failed writes on the next Store.
	if !cached && d.sharedkv.Set(ctx, []byte("ix/"+d.ID()+"/"+id.Key()), id.Bytes()) != nil {
		return nil
	}
	if len(meta.Chunks) > maxMutationWords {
		m.chunks = nil
		return nil
	}
	m.key = key
	m.chunks = append(m.chunks[:0], meta.Chunks...)
	return nil
}

// Touch records an access once the cache processor has selected the object.
// Metadata lookups (including Vary probes and PURGE) do not count as hits.
func (d *diskBucket) Touch(_ context.Context, id *object.ID) {
	d.promMu.Lock()
	defer d.promMu.Unlock()
	key := id.Hash()
	mark := d.cache.Get(key)
	if _, ok := d.cache.(*segments); ok {
		d.checkObjectLimit()
	}
	if mark == nil || mark.LastAccess() == 0 {
		return
	}

	now := time.Now()
	mark.SetLastAccess(now.Unix())
	mark.SetRefs(mark.Refs() + 1)

	if d.hkPromote == nil {
		return
	}
	if d.cooldowns != nil {
		if until := d.cooldowns.Peek(key); until != nil {
			if now.Before(*until) {
				cachePromotionCooldownHits.WithLabelValues(d.ID()).Inc()
				return
			}
			d.cooldowns.Remove(key)
		}
	}
	cfg := d.opt.Migration.Promote
	if cfg.Window > 0 && now.Sub(d.lastPromoteReset) >= cfg.Window {
		d.hkPromote.Clear()
		d.lastPromoteReset = now
	}
	d.hkPromote.Add(id.Bytes())
	if d.promoting[key] || d.hkPromote.Query(id.Bytes()) < uint32(cfg.MinHits) {
		return
	}

	// Reserve both slots before starting a worker. A later touch can retry
	// without queueing work or blocking the request on disk I/O.
	migration := d.migration
	policy, _ := migration.(storage.PromotionPolicy)
	if len(d.promoting) >= maxPromotionsPerBucket || (policy != nil && !policy.TryAcquirePromotion()) {
		cachePromotionSkippedTotal.WithLabelValues(d.ID()).Inc()
		return
	}
	d.promoting[key] = true
	d.workers.Go(func() {
		defer func() {
			d.promMu.Lock()
			delete(d.promoting, key)
			d.promMu.Unlock()
			if policy != nil {
				policy.ReleasePromotion()
			}
		}()
		ctx := context.Background()
		if err := migration.Promote(ctx, id, d); err != nil {
			log.Context(ctx).Warnf("promote %s failed: %v", id.Key(), err)
		} else {
			cacheMigrationTotal.WithLabelValues(d.ID(), "promote").Inc()
		}
	})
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
	// Keep cached reads routable while new chunk writes are paused.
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
	writes  *lifecycle.Gate
	once    sync.Once
	tmpPath string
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
	if d.paused.Load() || !d.writes.Begin() {
		return nil, "", os.ErrClosed
	}
	wpath := id.WPathSlice(d.path, index)
	_ = os.MkdirAll(filepath.Dir(wpath), d.fileMode)

	tmpPath := wpath + ".tmp" + rand.Text()
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, d.fileMode)
	if err != nil {
		d.writes.End()
		return nil, wpath, fmt.Errorf("bucket open-file chunk[%d] failed err %w", index, err)
	}

	writer := iobuf.ChunkWriterCloser(f, func() error {
		if err := os.Rename(tmpPath, wpath); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
		return nil
	})
	return &pendingChunk{WriteCloser: writer, writes: &d.writes, tmpPath: tmpPath}, wpath, nil
}

func (d *diskBucket) ReadChunkFile(ctx context.Context, id *object.ID, index uint32) (storage.File, string, error) {
	wpath := id.WPathSlice(d.path, index)
	f, err := os.OpenFile(wpath, d.fileFlag, d.fileMode)
	return f, wpath, err
}

// Validate the opened file before reserving memory. A sparse object may have
// only its last chunk cached, so use the chunk index, not the bitmap count.
func copyMigrationChunk(dst io.Writer, src storage.File, md *object.Metadata, index uint32) error {
	w, ok := dst.(storage.MigrationChunkWriter)
	if !ok {
		_, err := io.Copy(dst, src)
		return err
	}
	info, err := src.Stat()
	if err != nil {
		return err
	}
	n := info.Size()
	if n < 0 {
		return fmt.Errorf("chunk %d has negative size %d", index, n)
	}
	if md.BlockSize > 0 && md.Size > 0 {
		if uint64(index) > (md.Size-1)/md.BlockSize {
			return fmt.Errorf("chunk %d outside object size %d", index, md.Size)
		}
		want := min(md.BlockSize, md.Size-uint64(index)*md.BlockSize)
		if uint64(n) != want {
			return fmt.Errorf("chunk %d size %d, expected %d", index, n, want)
		}
	} else if (md.BlockSize > 0 && uint64(n) > md.BlockSize) || (md.Size > 0 && uint64(n) > md.Size) {
		return fmt.Errorf("chunk %d size %d exceeds metadata bounds", index, n)
	}
	return w.CopyChunk(src, n)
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
		var copyErr error
		if target, ok := dest.(*diskBucket); ok && target.demoteLimit != nil &&
			((d.storeType == storage.TypeWarm && dest.StoreType() == storage.TypeCold) ||
				(d.storeType == storage.TypeHot && dest.StoreType() == storage.TypeWarm)) {
			_, copyErr = iobuf.CopyLimited(ctx, wf, rf, target.demoteLimit)
		} else {
			copyErr = copyMigrationChunk(wf, rf, md, x)
		}
		if pending, ok := wf.(*pendingChunk); ok && copyErr != nil {
			_ = os.Remove(pending.tmpPath)
		}
		moveErr = errors.Join(copyErr, wf.Close())
	})

	if moveErr != nil {
		clog.Errorf("failed to move object %s chunks: %v", id.Key(), moveErr)
		return moveErr
	}

	// 2. Store metadata in target
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := bucket.StoreMigrated(ctx, d, dest, md); err != nil {
		clog.Errorf("failed to store metadata in target bucket for %s: %v", id.Key(), err)
		return err
	}

	// 3. Discard locally
	if err := d.discard(ctx, md); err != nil {
		clog.Errorf("failed to discard object %s from source bucket: %v", id.Key(), err)
		return err
	}

	return nil
}

func promotionWidth(objectLimit int) int {
	return min(max(objectLimit, 4096), maxPromotionWidth)
}

// SetMigration runs after the migrator has discovered all destination tiers.
func (d *diskBucket) SetMigration(migration storage.Migration) error {
	d.promMu.Lock()
	defer d.promMu.Unlock()
	select {
	case <-d.stop:
		return os.ErrClosed
	default:
	}
	// Keep the demotion callback even if this bucket has no promotion target.
	d.migration = migration
	policy, _ := migration.(storage.PromotionPolicy)
	if migration == nil || d.opt.Migration == nil || !d.opt.Migration.Enabled ||
		(d.storeType != storage.TypeWarm && d.storeType != storage.TypeCold) ||
		(policy != nil && !policy.CanPromote(d.storeType)) {
		d.hkPromote = nil
		d.cooldowns = nil
		return nil
	}
	if d.hkPromote == nil {
		d.hkPromote = heavykeeper.New(3, promotionWidth(d.opt.MaxObjectLimit), 0.9)
		if d.opt.Migration.Promote.Cooldown > 0 {
			d.cooldowns = lru.New[object.IDHash, time.Time](maxCooldownEntries)
		}
		d.lastPromoteReset = time.Now()
		if d.promoting == nil {
			d.promoting = make(map[object.IDHash]bool)
		}
	}
	return nil
}

// Close implements storage.Bucket.
func (d *diskBucket) Close() error {
	d.promMu.Lock()
	select {
	case <-d.stop:
	default:
		close(d.stop)
		if d.stopEviction != nil {
			d.stopEviction()
		}
	}
	d.migration = nil
	d.hkPromote = nil
	d.cooldowns = nil
	d.promMu.Unlock()
	d.workers.Wait()
	d.retryDomainCounts()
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
