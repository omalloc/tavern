package runner

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/omalloc/tavern/internal/bench/report"
	"github.com/omalloc/tavern/internal/bench/workload"
)

// Split whole seconds from the remainder to avoid overflowing on long runs.
func offset(i, q int64) time.Duration {
	return time.Duration(i/q)*time.Second + time.Duration(i%q)*time.Second/time.Duration(q)
}

func slots(d time.Duration, q int64) int64 {
	return int64(d/time.Second)*q + int64(d%time.Second)*q/int64(time.Second)
}

type job struct {
	index   int64
	path    string
	planned time.Time
	verify  bool
}

// In count mode the producer waits for space. In open mode it advances the
// sequence on every slot, even when the concurrency limit forces a drop.
func (c *client) load(ctx context.Context, g *workload.Generator, qps int, duration time.Duration) (report.Summary, []report.Window, error) {
	cfg := c.cfg
	count := cfg.Load.Requests
	q := int64(qps)
	if q > 0 {
		count = slots(duration, q)
	}
	n := min(int64(cfg.Load.MaxInflight), count)
	jobs := make(chan job, n)
	results := make(chan report.Sample, n)
	inflight := make(chan struct{}, n)
	var end time.Time // published to workers by the first job send
	var workers sync.WaitGroup
	for range n {
		workers.Go(func() {
			for j := range jobs {
				if ctx.Err() == nil && (j.planned.IsZero() || time.Now().Before(end)) {
					s := c.get(ctx, j.path, cfg.Workload.Range != "", j.verify, j.planned)
					if c.fillTTLs != nil {
						c.fillTTLs[j.index] = s.CacheSeconds
					}
					if c.probe != nil && s.Failure == "" {
						c.probe[j.index] = s.Status
					}
					results <- s
				}
				<-inflight
			}
		})
	}

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	random := rand.New(rand.NewPCG(cfg.Seed, 2))
	start := time.Now()
	end = start.Add(duration)
	collector := report.New(start, duration, cfg.Checks.MaxP99)
	done := make(chan struct{})
	go func() {
		for s := range results {
			collector.Add(s)
		}
		close(done)
	}()

	var peak, full int64
schedule:
	for i := int64(0); i < count && ctx.Err() == nil; i++ {
		j := job{index: i, path: g.Next(), verify: random.Float64() < cfg.Checks.Sample}
		if q > 0 {
			j.planned = start.Add(offset(i, q))
			if wait := time.Until(j.planned); wait > 0 {
				timer.Reset(wait)
				select {
				case <-ctx.Done():
					break schedule
				case <-timer.C:
				}
			}
			now := time.Now()
			if !now.Before(end) {
				break
			}
			// Allow for timer granularity, but never replay a long backlog.
			if now.Sub(j.planned) > cfg.Load.MaxLag {
				continue
			}
			select {
			case inflight <- struct{}{}:
			default:
				full++
				continue
			}
		} else {
			select {
			case <-ctx.Done():
				break schedule
			case inflight <- struct{}{}:
			}
		}
		peak = max(peak, int64(len(inflight)))
		jobs <- j
	}
	close(jobs)
	workers.Wait()
	close(results)
	<-done
	if q == 0 {
		duration = time.Since(start)
	} else if wait := time.Until(end); wait > 0 && ctx.Err() == nil {
		timer.Reset(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return report.Summary{}, nil, err
	}
	s, windows := collector.Finish(duration, count, peak)
	s.DroppedFull = full
	s.DroppedLate = s.Dropped - full
	return s, windows, nil
}
