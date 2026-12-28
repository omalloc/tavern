package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"golang.org/x/time/rate"

	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/storage/bucket/disk"
)

var _ v1.Migrator = (*writebackStorage)(nil)
var _ v1.AccessObserver = (*writebackStorage)(nil)

type writebackStorage struct {
	*migratorStorage
	cfg                conf.Migration
	acceptReplica      func(v1.Bucket) bool
	ctx                context.Context
	cancel             context.CancelFunc
	workers            sync.WaitGroup
	shutdown           sync.Once
	closeErr           error
	catalog            map[string]*catalog
	queues             map[string]*replicaQueue
	limit              *rate.Limiter
	copies, promotions chan struct{}
	reuse, heat        *accessWindow
}

type catalog struct {
	db      *pebble.DB
	gate    sync.RWMutex
	locks   [256]rootLock
	offline bool
}

type rootLock struct {
	sync.Mutex
	epoch atomic.Uint64
}

func prepareWritebackLayout(c *conf.Storage) (map[string]string, error) {
	var indexes []string
	paths := map[string]bool{}
	catalogs := map[string]string{}
	global := &globalBucketOption{Driver: c.Driver, DBType: c.DBType, DBPath: c.DBPath}
	for _, bc := range c.Buckets {
		if bc == nil || (bc.Type != v1.TypeHot && bc.Type != v1.TypeWarm) {
			return nil, fmt.Errorf("writeback needs explicit hot and warm buckets")
		}
		b := mergeConfig(global, bc)
		if b.Driver != "native" || b.DBType != "pebble" {
			return nil, fmt.Errorf("writeback requires native buckets with pebble")
		}
		dirs := []string{b.Path, b.DBPath}
		if b.Type == v1.TypeHot {
			catalogs[b.Path] = b.DBPath + ".catalog"
			dirs = append(dirs, catalogs[b.Path])
		}
		indexes = append(indexes, dirs[1:]...)
		for _, dir := range dirs {
			dir = filepath.Clean(dir)
			if !filepath.IsAbs(dir) || dir == "/" || paths[dir] {
				return nil, fmt.Errorf("writeback requires separate absolute paths, got %q", dir)
			}
			paths[dir] = true
			// The mounted parent must already exist. Never create a missing mount.
			if info, err := os.Stat(filepath.Dir(dir)); filepath.Dir(dir) != filepath.Clean(b.Path) && (err != nil || !info.IsDir()) {
				return nil, fmt.Errorf("missing parent directory for %q", dir)
			}
		}
	}
	if len(catalogs) == 0 || len(catalogs) == len(c.Buckets) {
		return nil, fmt.Errorf("writeback requires both hot and warm buckets")
	}
	// An old physical index would expose legacy objects to replica eviction.
	for _, dir := range indexes {
		marker := filepath.Join(dir, ".tavern-writeback-v1")
		if info, err := os.Lstat(marker); err == nil && info.IsDir() {
			continue
		}
		files, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if len(files) != 0 {
			return nil, fmt.Errorf("writeback refuses to reuse non-empty index %q", dir)
		}
		if err := os.MkdirAll(marker, 0755); err != nil {
			return nil, err
		}
	}
	return catalogs, nil
}

func newWriteback(c *conf.Storage, logger log.Logger) (v1.Migrator, error) {
	paths, err := prepareWritebackLayout(c)
	if err != nil {
		return nil, err
	}
	// Reuse the physical selectors without installing destructive migration callbacks.
	layout := *c
	layout.Migration = &conf.Migration{Mode: "writeback"}
	layout.DirAware = nil
	layers, err := newLayers(&layout, logger)
	if err != nil {
		return nil, err
	}
	cfg := *c.Migration
	w := cfg.WriteBack
	s := &writebackStorage{
		migratorStorage: layers,
		cfg:             cfg,
		catalog:         make(map[string]*catalog),
		queues:          make(map[string]*replicaQueue),
		limit:           newBudget(w.MaxBytesPerSecond),
		copies:          make(chan struct{}, min(w.MaxConcurrency, len(layers.warmBucket))),
		promotions:      make(chan struct{}, min(cfg.Promote.MaxConcurrency, len(layers.warmBucket))),
		reuse:           newAccessWindow(cfg.Admission.Window),
		heat:            newAccessWindow(cfg.Promote.Window),
	}
	s.acceptReplica = disk.AcceptReplica
	s.ctx, s.cancel = context.WithCancel(context.Background())
	for path, dir := range paths {
		db, err := pebble.Open(dir, &pebble.Options{Logger: s.log})
		if err != nil {
			_ = s.Close()
			return nil, err
		}
		s.catalog[path] = &catalog{db: db}
	}
	for _, b := range s.Buckets() {
		if err := disk.SetReplicaEviction(b, s.evictReplica); err != nil {
			_ = s.Close()
			return nil, err
		}
	}
	for _, b := range layers.warmBucket {
		q := newReplicaQueue(w)
		s.queues[b.ID()] = q
		s.workers.Go(func() { s.run(q) })
	}
	s.workers.Go(s.observeQueues)
	s.log.Infof("writeback: first write hot, %d hot, %d warm, %d bytes/s per HDD, %d bytes/s total", len(paths), len(s.queues), w.PerDiskBytesPerSecond, w.MaxBytesPerSecond)
	return s, nil
}

func (s *writebackStorage) Close() error {
	s.shutdown.Do(func() {
		s.cancel()
		s.workers.Wait()
		for id := range s.queues {
			oldestSeconds.DeletePartialMatch(map[string]string{"bucket": id})
		}
		for _, c := range s.catalog {
			c.gate.Lock()
			c.offline = true
			s.closeErr = errors.Join(s.closeErr, c.db.Close())
			c.gate.Unlock()
		}
		s.closeErr = errors.Join(s.closeErr, s.migratorStorage.Close())
	})
	return s.closeErr
}

func (s *writebackStorage) Select(ctx context.Context, id *object.ID) v1.Bucket {
	if s.ctx.Err() != nil || id.Path() == "" || strings.ContainsRune(id.Path(), 0) {
		return s.nopBucket
	}
	return s.route(ctx, id)
}

func (s *writebackStorage) route(ctx context.Context, id *object.ID) *writebackBucket {
	root := object.NewID(id.Path())
	hot := s.hotSelector.Select(ctx, root)
	warm := s.warmSelector.Select(ctx, root)
	cat := s.catalog[hot.ID()]
	lock := &cat.locks[root.Bytes()[0]]
	return &writebackBucket{Bucket: hot, warm: warm, selected: id, s: s, cat: cat, lock: lock, epoch: lock.epoch.Load()}
}

// Physical eviction removes one location, never the other replica.
func (s *writebackStorage) evictReplica(_ v1.Bucket, phys *object.ID) error {
	id := logicalID(phys)
	if id == nil {
		return nil
	}
	b := s.route(s.ctx, id)
	if !b.begin() {
		return os.ErrClosed
	}
	defer b.end()
	r, err := b.cat.get(id)
	if errors.Is(err, v1.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case sameID(r.Hot, phys):
		r.Hot = nil
		if r.Warm != nil {
			s.heat.counts.Delete(r.Warm.Bytes())
		}
		r.CoolUntil = time.Now().Add(s.cfg.Promote.PromotionCooldown()).UnixNano()
	case sameID(r.Warm, phys):
		r.Warm = nil
	default:
		return nil
	}
	if r.Hot == nil && r.Warm == nil {
		return b.cat.db.Delete(recordKey(id), pebble.Sync)
	}
	return b.cat.put(r)
}
