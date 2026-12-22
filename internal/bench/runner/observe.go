package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/omalloc/tavern/internal/bench/origin"
)

// Only compare quiescent snapshots, including the last response's body writes.
func (c *client) snapshot(ctx context.Context) (origin.Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Target.Timeout)
	defer cancel()
	for {
		var s origin.Snapshot
		err := fetch(ctx, c.control, c.cfg.Origin.URL+origin.StatsPath, func(r io.Reader) error { return json.NewDecoder(r).Decode(&s) })
		if err != nil {
			return s, fmt.Errorf("read benchmark origin: %w", err)
		}
		if s.Instance == "" || s.Size != c.cfg.Workload.Size || s.Options != c.cfg.Origin ||
			(c.cfg.Workload.Mode == "ttl_window" && s.TTLObjects != c.cfg.Load.Requests) {
			return s, fmt.Errorf("origin settings differ from scenario, start mockserver -bench with the same file")
		}
		if s.Active == 0 {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return s, fmt.Errorf("waiting for origin to drain: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Tavern exports Prometheus text samples without timestamps. Retain complete
// label sets so that hits on different storage tiers stay distinguishable.
func (c *client) metrics(ctx context.Context) (map[string]float64, error) {
	if !c.cfg.Target.Metrics {
		return nil, nil
	}
	out := map[string]float64{}
	err := fetch(ctx, c.target, "http://localhost/metrics", func(r io.Reader) error {
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			line := scanner.Text()
			idx := strings.LastIndexByte(line, ' ')
			if idx < 0 || !strings.HasPrefix(line, "tr_tavern_") {
				continue
			}
			key := line[:idx]
			name, _, _ := strings.Cut(key, "{")
			switch name {
			case "tr_tavern_cache_requests_total", "tr_tavern_cache_fillrange_total",
				"tr_tavern_upstream_request_duration_seconds_count", "tr_tavern_cache_flush_failed_total",
				"tr_tavern_cache_chunk_write_total", "tr_tavern_collapse_requests_total",
				"tr_tavern_indexdb_operation_duration_seconds_count", "tr_tavern_cache_evictions_total",
				"tr_tavern_cache_migration_total", "tr_tavern_cache_expired_discards_total":
				v, err := strconv.ParseFloat(line[idx+1:], 64)
				if err != nil {
					return err
				}
				out[key] = v
			}
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		// No cache label series exist before the first request on a fresh bucket.
		if len(out) == 0 && c.cfg.Workload.Mode != "eviction" && c.cfg.Workload.Mode != "ttl_window" {
			return fmt.Errorf("no Tavern counters in /metrics")
		}
		return nil
	})
	return out, err
}
