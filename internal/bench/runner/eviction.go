package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/internal/bench/report"
	"github.com/omalloc/tavern/internal/bench/workload"
)

func (c *client) residents(ctx context.Context) (int64, error) {
	var buckets map[string]int64
	err := fetch(ctx, c.target, "http://localhost/plugin/qs/disk", func(r io.Reader) error {
		return json.NewDecoder(r).Decode(&buckets)
	})
	if err != nil {
		return 0, fmt.Errorf("read object counts (enable qs-plugin): %w", err)
	}
	objects, ok := buckets["/"] // memoryBucket.ID()
	if !ok || len(buckets) != 1 {
		return 0, fmt.Errorf("%s requires one dedicated memory bucket", c.cfg.Workload.Mode)
	}
	return objects, nil
}

func counter(metrics map[string]float64, name, label string) int64 {
	var total float64
	for key, value := range metrics {
		if strings.HasPrefix(key, "tr_tavern_"+name+"{") && strings.Contains(key, label) {
			total += value
		}
	}
	return int64(total)
}

// The fill is also the cold baseline. A calibration key would consume a slot
// and cause one extra eviction, so this trial starts with an empty bucket.
func (c *client) eviction(ctx context.Context, run string, series *json.Encoder, progress io.Writer) (*report.Eviction, report.Summary, error) {
	var probe report.Summary
	initial, err := c.residents(ctx)
	if err != nil {
		return nil, probe, err
	}
	if initial != 0 {
		return nil, probe, fmt.Errorf("bucket contains %d objects, restart the dedicated test instance for a cold run", initial)
	}
	cfg := c.cfg
	n, remaining := cfg.Load.Requests, cfg.Checks.ResidentObjects
	g := workload.New(cfg.Workload, cfg.Seed, run)
	e := &report.Eviction{Order: g.Order(int(n))}
	fillClient, fillCfg := *c, *cfg
	fillCfg.Checks.OriginRequests = nil
	fillClient.cfg = &fillCfg
	if cfg.Workload.Mode == "ttl_window" {
		start, end := cfg.Origin.Window.Bounds(n)
		remaining = n - (end - start)
		e.Expiry = &report.Expiry{FirstID: start + 1, LastID: end, CacheTimes: make([]int, n)}
		fillClient.fillTTLs = e.Expiry.CacheTimes
	}
	started := time.Now()
	e.Fill, err = fillClient.measure(ctx, run, g, 0, "fill", series)
	if err != nil {
		return nil, probe, err
	}
	e.Fill.Run, e.Fill.Repetition = run, 1
	e.AfterFill, err = c.residents(ctx)
	if err != nil {
		return nil, probe, err
	}
	e.Evicted = counter(e.Fill.Metrics, "cache_evictions_total", `reason="object_limit"`)
	fmt.Fprintf(progress, "fill=%d miss=%d resident=%d object_evictions=%d\n", n, e.Fill.Cache[storage.CacheMiss.String()], e.AfterFill, e.Evicted)
	if e.Expiry != nil {
		// Start the wait after even the last short-lived object is stored.
		// Tavern checks the Unix-second deadline on lookup.
		select {
		case <-ctx.Done():
			return nil, probe, ctx.Err()
		case <-time.After(time.Duration(cfg.Origin.Window.Seconds) * time.Second):
		}
		e.Expiry.AfterWait, err = c.residents(ctx)
		if err != nil {
			return nil, probe, err
		}
		fmt.Fprintf(progress, "wait=%ds resident=%d\n", cfg.Origin.Window.Seconds, e.Expiry.AfterWait)
	}

	// Replaying in the original order would cascade misses on an ordinary
	// write-through origin. The benchmark origin sends no-store on probe misses.
	reader := *c
	reader.probe = make([]string, n)
	probe, err = reader.measure(ctx, run, g, 0, "probe", series)
	if err != nil {
		return nil, probe, err
	}
	e.AfterProbe, err = c.residents(ctx)
	if err != nil {
		return nil, probe, err
	}
	e.Status = reader.probe
	check := func(ok bool, reason string) {
		if !ok {
			probe.Violations = append(probe.Violations, reason)
		}
	}
	check(e.Fill.Cache[storage.CacheMiss.String()] == n && e.Fill.Origin.Requests == n && len(e.Fill.Violations) == 0, "cold_fill")
	removed := n - remaining
	if x := e.Expiry; x != nil {
		x.Expired = counter(probe.Metrics, "cache_expired_discards_total", "")
		x.Compare(e.Order, e.Status, cfg.Origin.Window.Seconds, cfg.Origin.MaxAge)
		check(e.AfterFill == n && x.AfterWait == n, "resident_before_probe")
		check(counter(e.Fill.Metrics, "cache_evictions_total", "") == 0, "capacity_evictions")
		check(x.Expired == removed && counter(e.Fill.Metrics, "cache_expired_discards_total", "") == 0, "expired_discards")
		check(x.HeaderMismatches == 0, "x_cache_time")
		check(x.StatusMismatches == 0, "ttl_window_positions")
		fmt.Fprintf(progress, "expired=%d resident=%d header_mismatches=%d status_mismatches=%d\n", x.Expired, e.AfterProbe, x.HeaderMismatches, x.StatusMismatches)
	} else {
		check(e.AfterFill == remaining, "resident_after_fill")
		check(e.Evicted == removed && counter(e.Fill.Metrics, "cache_evictions_total", "") == e.Evicted, "object_limit_evictions")
	}
	check(e.AfterProbe == remaining, "resident_after_probe")
	check(counter(e.Fill.Metrics, "cache_chunk_write_total", `result="success"`) >= n &&
		counter(e.Fill.Metrics, "cache_flush_failed_total", "") == 0 &&
		counter(e.Fill.Metrics, "cache_chunk_write_total", `result="failed"`) == 0, "fill_writes")
	check(probe.Window.Hits == remaining && probe.Cache[storage.CacheMiss.String()] == removed && probe.Origin.Requests == removed, "probe_accounting")
	check(counter(probe.Metrics, "cache_chunk_write_total", "") == 0 && counter(probe.Metrics, "cache_evictions_total", "") == 0, "probe_changed_cache")
	check(time.Since(started)+time.Second < time.Duration(cfg.Origin.MaxAge)*time.Second, "ttl_too_short")
	return e, probe, nil
}
