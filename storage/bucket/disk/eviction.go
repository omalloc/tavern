package disk

import (
	"context"
	"errors"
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

func diskPercent(path string) (float64, error) {
	usage, err := disk.Usage(path)
	if err != nil {
		return 0, err
	}
	return usage.UsedPercent, nil
}

func (d *diskBucket) track(meta *object.Metadata, demoted bool) {
	key := meta.ID.Hash()
	d.promMu.Lock()
	if !d.cache.Has(key) {
		d.cache.Set(key, storage.NewMark(meta.LastRefUnix, meta.Refs))
	}
	if demoted && d.cooldowns != nil {
		d.hkPromote.Delete(meta.ID.Bytes())
		// Peek on hits and reinsert on demotion keep the oldest deadline
		// first when the bounded cache fills up.
		d.cooldowns.Remove(key)
		d.cooldowns.Set(key, time.Now().Add(d.opt.Migration.Promote.Cooldown))
	}
	d.promMu.Unlock()
	d.checkObjectLimit()
}

func (d *diskBucket) untrack(key object.IDHash) {
	d.promMu.Lock()
	defer d.promMu.Unlock()
	d.cache.Remove(key)
	if d.cooldowns != nil {
		d.cooldowns.Remove(key)
	}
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
	ctx := context.Background()
	md, err := d.indexdb.Get(ctx, key[:])
	if errors.Is(err, storage.ErrKeyNotFound) {
		d.untrack(key)
		return nil
	}
	if err != nil {
		return err
	}
	d.promMu.Lock()
	migration := d.migration
	d.promMu.Unlock()
	if migration != nil && (d.storeType == storage.TypeWarm || d.storeType == storage.TypeHot) {
		if err := migration.Demote(ctx, md.ID, d); err == nil {
			d.untrack(key)
			cacheMigrationTotal.WithLabelValues(d.ID(), "demote").Inc()
			bucket.Evictions.WithLabelValues(d.ID(), "demote").Inc()
			return nil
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
