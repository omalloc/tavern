package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/time/rate"

	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/pkg/iobuf"
	"github.com/omalloc/tavern/pkg/metrics"
)

var (
	replicaTasks  = promauto.NewCounterVec(prometheus.CounterOpts{Namespace: metrics.Namespace, Name: "cache_replica_tasks_total", Help: "Background replica task outcomes."}, []string{"bucket", "direction", "result"})
	replicaBytes  = promauto.NewCounterVec(prometheus.CounterOpts{Namespace: metrics.Namespace, Name: "cache_replica_io_bytes_total", Help: "Bytes copied including failed attempts."}, []string{"bucket", "direction"})
	oldestSeconds = promauto.NewGaugeVec(prometheus.GaugeOpts{Namespace: metrics.Namespace, Name: "cache_replica_oldest_seconds", Help: "Age of oldest queued or in-flight replica."}, []string{"bucket", "direction"})
	queueBytes    = promauto.NewGaugeVec(prometheus.GaugeOpts{Namespace: metrics.Namespace, Name: "cache_replica_queue_bytes", Help: "Queued and in-flight replica bytes."}, []string{"bucket", "direction"})
)

type replicaTask struct {
	id        *object.ID
	version   string
	size      uint64
	direction string
	hdd       string
	queued    time.Time
}

type replicaQueue struct {
	mu              sync.Mutex
	stopped         bool
	limit           *rate.Limiter
	jobs            chan replicaTask
	pending         map[string]replicaTask
	bytes, maxBytes uint64
}

func newBudget(n int) *rate.Limiter { return rate.NewLimiter(rate.Limit(n), min(n, 32<<10)) }
func newReplicaQueue(w conf.WriteBack) *replicaQueue {
	return &replicaQueue{limit: newBudget(w.PerDiskBytesPerSecond), maxBytes: w.PerDiskQueueBytes,
		jobs: make(chan replicaTask, w.PerDiskQueueItems), pending: make(map[string]replicaTask)}
}

func (q *replicaQueue) offer(t replicaTask) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, exists := q.pending[t.version]; q.stopped || exists {
		return
	}
	if len(q.pending) >= cap(q.jobs) || t.size > q.maxBytes-q.bytes {
		replicaTasks.WithLabelValues(t.hdd, t.direction, "full").Inc()
		return
	}
	t.queued = time.Now()
	q.pending[t.version] = t
	q.bytes += t.size
	queueBytes.WithLabelValues(t.hdd, t.direction).Add(float64(t.size))
	q.jobs <- t // pending also includes the running job, so this cannot block.
}

func (q *replicaQueue) finish(t replicaTask, result string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.pending, t.version)
	q.bytes -= t.size
	queueBytes.WithLabelValues(t.hdd, t.direction).Sub(float64(t.size))
	replicaTasks.WithLabelValues(t.hdd, t.direction, result).Inc()
}

func (s *writebackStorage) OnAccess(bucket v1.Bucket, id *object.ID) func() {
	b, ok := bucket.(*writebackBucket)
	if !ok {
		return nil
	}
	return func() {
		if !b.begin() {
			return
		}
		defer b.end()
		r, err := b.cat.get(id)
		if err != nil || b.aborted || r.Version != b.seen[id.Hash()] || b.epoch != b.lock.epoch.Load() {
			return
		}
		md := r.Meta
		t := replicaTask{id: id, version: r.Version, size: md.Size, hdd: b.warm.ID(), direction: "writeback"}
		var result string
		switch {
		case r.Warm != nil && r.Hot != nil:
			result = "replicated"
		case md.Size > s.cfg.WriteBack.PerDiskQueueBytes:
			result = "oversize"
		case r.Hot != nil:
			result = admissionResult(md, s.cfg.Admission, s.reuse.hits(r.Hot.Bytes(), true))
		case r.Warm != nil:
			if time.Now().UnixNano() < r.CoolUntil {
				return
			}
			t.direction = "promote"
			result = admissionResult(md, conf.Admission{MinHits: s.cfg.Promote.MinHits}, s.heat.hits(r.Warm.Bytes(), true))
		default:
			return
		}
		admissionTotal.WithLabelValues(result).Inc()
		if result == "accepted" {
			s.queues[t.hdd].offer(t)
		}
	}
}

func (s *writebackStorage) observeQueues() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-tick.C:
			for id, q := range s.queues {
				ages := map[string]float64{"writeback": 0, "promote": 0}
				q.mu.Lock()
				for _, t := range q.pending {
					ages[t.direction] = max(ages[t.direction], now.Sub(t.queued).Seconds())
				}
				q.mu.Unlock()
				for direction, age := range ages {
					oldestSeconds.WithLabelValues(id, direction).Set(age)
				}
			}
		}
	}
}

func (s *writebackStorage) run(q *replicaQueue) {
	for {
		select {
		case <-s.ctx.Done():
			q.mu.Lock()
			q.stopped = true
			q.mu.Unlock()
			for len(q.jobs) > 0 {
				q.finish(<-q.jobs, "cancelled")
			}
			return
		case task := <-q.jobs:
			q.finish(task, s.transfer(q, task))
		}
	}
}

func (s *writebackStorage) transfer(q *replicaQueue, t replicaTask) string {
	slots := s.copies
	if t.direction == "promote" {
		slots = s.promotions
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-s.ctx.Done():
		return "cancelled"
	}
	for attempt := 0; attempt < 2; attempt++ {
		err := s.copyReplica(q, t)
		switch {
		case err == nil:
			return "success"
		case errors.Is(err, errSuperseded), errors.Is(err, v1.ErrKeyNotFound):
			return "stale"
		case errors.Is(err, context.Canceled), errors.Is(err, os.ErrClosed):
			return "cancelled"
		case attempt == 1:
			s.log.Warnf("copy replica %s: %v", t.id.HashStr(), err)
			return "failed"
		}
		replicaTasks.WithLabelValues(t.hdd, t.direction, "retry").Inc()
		select {
		case <-s.ctx.Done():
			return "cancelled"
		case <-time.After(100 * time.Millisecond):
		}
	}
	return "failed"
}

func (s *writebackStorage) copyReplica(q *replicaQueue, t replicaTask) error {
	b := s.route(s.ctx, t.id)
	if !b.begin() {
		return os.ErrClosed
	}
	r, err := b.cat.get(t.id)
	b.end()
	if err != nil {
		return err
	}
	src, dst, source := b.Bucket, b.warm, r.Hot
	ttl := s.cfg.Admission.MinRemainingTTL
	promote := t.direction == "promote"
	if promote {
		src, dst, source = b.warm, b.Bucket, r.Warm
		ttl = 0
	}
	if source == nil || r.Meta.BlockSize == 0 || r.Meta.Size != t.size || !r.Meta.HasComplete() || r.Version != t.version || r.Hot != nil && r.Warm != nil || time.Until(time.Unix(r.Meta.ExpiresAt, 0)) < ttl {
		return errSuperseded
	}
	if !s.acceptReplica(dst) {
		return os.ErrClosed
	}
	target := physicalID(t.id)
	committed := false
	defer func() {
		if !committed {
			if dst.Exist(s.ctx, target.Bytes()) {
				b.cleanup(dst, target)
			}
			r.Meta.Chunks.Range(func(i uint32) { _ = os.Remove(target.WPathSlice(dst.Path(), i)) })
		}
	}()
	for i, count := uint32(0), r.Meta.Chunks.Count(); int(i) < count; i++ {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if b.epoch != b.lock.epoch.Load() || !s.acceptReplica(dst) {
			return errSuperseded
		}
		if !r.Meta.Chunks.Contains(i) {
			return errSuperseded
		}
		reader, _, err := src.ReadChunkFile(s.ctx, source, i)
		if err != nil {
			return err
		}
		writer, _, err := dst.WriteChunkFile(s.ctx, target, i)
		if err != nil {
			reader.Close()
			return err
		}
		n, err := iobuf.CopyLimited(s.ctx, writer, reader, s.limit, q.limit)
		replicaBytes.WithLabelValues(t.hdd, t.direction).Add(float64(n))
		if err = errors.Join(err, reader.Close(), writer.Close()); err != nil {
			return err
		}
		if uint64(n) != min(r.Meta.BlockSize, t.size-uint64(i)*r.Meta.BlockSize) {
			return fmt.Errorf("replica chunk %d length %d", i, n)
		}
	}
	if !b.begin() {
		return os.ErrClosed
	}
	defer b.end()
	current, err := b.cat.get(t.id)
	if err != nil {
		return err
	}
	if current.Version != t.version || time.Until(time.Unix(current.Meta.ExpiresAt, 0)) < ttl ||
		promote && (!sameID(current.Warm, source) || current.Hot != nil) ||
		!promote && (!sameID(current.Hot, source) || current.Warm != nil) {
		return errSuperseded
	}
	if err = storePhysical(s.ctx, dst, target, current.Meta); err != nil {
		return err
	}
	if promote {
		current.Hot = target
		dst.Touch(s.ctx, target)
	} else {
		current.Warm = target
	}
	if err = b.cat.put(current); err != nil {
		return err
	}
	committed = true
	return nil
}
