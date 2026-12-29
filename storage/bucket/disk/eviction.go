package disk

import (
	"context"
	"errors"
	"net/url"
	"time"

	"github.com/shirou/gopsutil/v4/disk"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/storage/bucket"
)

const (
	lowWater      = 80
	highWater     = 85
	criticalWater = 95
	checkInterval = 10 * time.Second
)

func volumeSize(path string) (uint64, error) {
	usage, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return usage.Total, nil
}

func diskPercent(path string) (float64, error) {
	usage, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return usage.UsedPercent, nil
}

func (d *diskBucket) track(meta *object.Metadata, demoted bool) bool {
	key := meta.ID.Hash()
	var added bool
	d.promMu.Lock()
	switch cache := d.cache.(type) {
	case *segments:
		added = cache.track(meta)
	case *frequencyIndex:
		if !cache.Has(key) {
			cache.Set(key, storage.NewMark(meta.LastRefUnix, meta.Refs))
			added = true
		}
	}
	if demoted && d.cooldowns != nil {
		d.hkPromote.Delete(meta.ID.Bytes())
		// Peek on hits and reinsert on demotion keep the oldest deadline
		// first when the bounded cache fills up.
		d.cooldowns.Remove(key)
		d.cooldowns.Set(key, time.Now().Add(d.opt.Migration.Promote.Cooldown))
	}
	d.promMu.Unlock()

	// Startup replay, range fills and refreshes can all observe the same object.
	m := &d.mutations[key[0]]
	if !added && m.pending == nil {
		return false
	}
	if u, err := url.Parse(meta.ID.Path()); err == nil {
		if added {
			d.adjustDomain(m, u.Host, 1)
		} else {
			d.adjustDomain(m, u.Host, 0)
		}
	}
	return added
}

// Called under the object's mutation lock. Opposite transitions cancel even
// when SharedKV is down, so removing an uncounted object cannot debit a peer.
func (d *diskBucket) adjustDomain(m *mutation, host string, delta int) {
	delta += m.pending[host]
	ctx := context.Background()
	var err error
	if delta > 0 {
		_, err = d.sharedkv.Incr(ctx, []byte("if/domain/"+host), uint32(delta))
	} else if delta < 0 {
		_, err = d.sharedkv.Decr(ctx, []byte("if/domain/"+host), uint32(-delta))
	}
	if err != nil && !errors.Is(err, storage.ErrSharedKVKeyNotFound) {
		if m.pending == nil {
			m.pending = make(map[string]int)
		}
		m.pending[host] = delta
		d.retryCounters.Store(true)
		log.Context(ctx).Warnf("adjust domain %s by %d: %v", host, delta, err)
		return
	}
	delete(m.pending, host)
	if len(m.pending) == 0 {
		m.pending = nil
	}
}

// An evicted object may never be written again. Reuse the disk sampling timer.
func (d *diskBucket) retryDomainCounts() {
	if !d.retryCounters.Swap(false) {
		return
	}
	for i := range d.mutations {
		m := &d.mutations[i]
		m.Lock()
		for host := range m.pending {
			d.adjustDomain(m, host, 0)
		}
		m.Unlock()
	}
}

func (d *diskBucket) untrack(key object.IDHash) bool {
	d.promMu.Lock()
	defer d.promMu.Unlock()
	if d.cooldowns != nil {
		d.cooldowns.Remove(key)
	}
	return d.cache.Remove(key)
}

func (d *diskBucket) checkObjectLimit() {
	if d.overLimit() {
		// Only coalesce wakeups. Candidates stay in the cache until cleanup succeeds.
		select {
		case d.checkLimit <- struct{}{}:
		default:
		}
	}
}

func (d *diskBucket) overLimit() bool {
	if s, ok := d.cache.(*segments); ok && s.overLimit() {
		return true
	}
	return d.opt.MaxObjectLimit > 0 && d.cache.Len() > d.opt.MaxObjectLimit
}

func (d *diskBucket) startEviction(usage func(string) (float64, error)) {
	var reclaim bool
	sample := func() bool {
		used, err := usage(d.path)
		if err != nil {
			log.Warnf("check disk usage %s: %v", d.path, err)
			return false
		}
		reclaim = used >= highWater || (reclaim && used > lowWater)
		d.reclaiming.Store(reclaim)
		pause := used >= criticalWater
		if d.paused.Swap(pause) != pause {
			log.Warnf("disk %s usage %.2f%%, writes paused=%t", d.path, used, pause)
		}
		return reclaim
	}
	sample()
	d.workers.Go(func() {
		timer := time.NewTimer(checkInterval)
		defer timer.Stop()
		for {
			pressure := false
			select {
			case <-d.stop:
				return
			case <-d.checkLimit:
			case <-timer.C:
				d.retryDomainCounts()
				pressure = sample()
				timer.Reset(checkInterval)
			}
			if err := d.evictBatch(pressure); err != nil {
				log.Warnf("evict from %s: %v", d.path, err)
				timer.Reset(checkInterval)
				continue
			}
			if pressure && d.cache.Len() > 0 {
				delay := 100 * time.Millisecond
				if d.paused.Load() {
					delay = 0
				}
				timer.Reset(delay)
			}
			d.checkObjectLimit()
		}
	})
}

func (d *diskBucket) evictBatch(pressure bool) error {
	batch := 32
	if d.paused.Load() {
		batch = 128
	}
	for range batch {
		select {
		case <-d.stop:
			return nil
		default:
		}
		if !pressure && !d.overLimit() {
			break
		}
		key, ok := d.cache.LeastUsed(object.IDHash{})
		if !ok {
			break
		}
		if err := d.evictOne(key, pressure); err != nil {
			return err
		}
	}
	return nil
}

func (d *diskBucket) evictOne(key object.IDHash, pressure bool) error {
	ctx := d.evictionCtx
	if ctx == nil {
		ctx = context.Background()
	}
	md, err := d.indexdb.Get(ctx, key[:])
	if errors.Is(err, storage.ErrKeyNotFound) {
		// A concurrent Remove may have committed Delete but still own the mark.
		m := &d.mutations[key[0]]
		if !m.TryLock() {
			return nil
		}
		defer m.Unlock()
		// A refill may have committed between the miss and TryLock.
		if _, err = d.indexdb.Get(ctx, key[:]); !errors.Is(err, storage.ErrKeyNotFound) {
			return err
		}
		d.untrack(key)
		if m.key == key {
			m.chunks = nil
		}
		return nil
	}
	if err != nil {
		return err
	}
	d.promMu.Lock()
	migration := d.migration
	evictReplica := d.evictReplica
	d.promMu.Unlock()
	if evictReplica != nil {
		if err := evictReplica(d, md.ID); err != nil {
			return err
		}
	}
	if policy, ok := migration.(storage.DemotionPolicy); ok && !policy.AllowDemotion(md, d) {
		migration = nil
	}
	if migration != nil && (d.storeType == storage.TypeWarm || d.storeType == storage.TypeHot) {
		if err := migration.Demote(ctx, md.ID, d); err == nil {
			// Migrate already discarded the source. A new fill may own the key now.
			cacheMigrationTotal.WithLabelValues(d.ID(), "demote").Inc()
			bucket.Evictions.WithLabelValues(d.ID(), "demote").Inc()
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			log.Warnf("demote %s: %v", md.ID.Key(), err)
		}
	}
	if err := d.discard(ctx, md); err != nil {
		return err
	}
	reason := "lru"
	if pressure {
		reason = "disk"
	}
	bucket.Evictions.WithLabelValues(d.ID(), reason).Inc()
	return nil
}

// SetReplicaEviction coordinates physical eviction with the writeback catalog.
func SetReplicaEviction(b storage.Bucket, evict func(storage.Bucket, *object.ID) error) error {
	d, ok := b.(*diskBucket)
	if !ok || evict == nil {
		return errors.New("replica eviction requires a native bucket and a callback")
	}
	d.promMu.Lock()
	d.evictReplica = evict
	d.promMu.Unlock()
	d.startEviction(diskPercent)
	return nil
}

func AcceptReplica(b storage.Bucket) bool {
	d, ok := b.(*diskBucket)
	return ok && !d.reclaiming.Load() && !d.paused.Load()
}
