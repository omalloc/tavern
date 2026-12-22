// Package runner coordinates isolated benchmark trials against a real Tavern.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"slices"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/report"
	"github.com/omalloc/tavern/internal/bench/workload"
)

type Capacity struct {
	Target     int     `json:"target_qps"`
	Min        float64 `json:"min_success_qps"`
	Median     float64 `json:"median_success_qps"`
	Max        float64 `json:"max_success_qps"`
	LowerBound bool    `json:"lower_bound"`
}

type Result struct {
	Started   time.Time        `json:"started_at"`
	GoVersion string           `json:"go_version"`
	CPUs      int              `json:"cpus"`
	Config    *bench.Config    `json:"config"`
	Trials    []report.Summary `json:"trials"`
	Eviction  *report.Eviction `json:"eviction,omitempty"`
	Best      *Capacity        `json:"highest_passing_step,omitempty"`
	Passed    bool             `json:"passed"`
}

func Run(ctx context.Context, cfg *bench.Config, progress, series io.Writer) (*Result, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c := newClient(cfg)
	defer c.target.CloseIdleConnections()
	defer c.control.CloseIdleConnections()
	result := &Result{Started: time.Now(), GoVersion: runtime.Version(), CPUs: runtime.NumCPU(), Config: cfg, Passed: true}
	steps := cfg.Load.Steps
	if cfg.Load.Mode == "count" {
		steps = []int{0}
	}
	enc := json.NewEncoder(series)
	for _, qps := range steps {
		var rates []float64
		for i := 1; i <= cfg.Load.Repetitions; i++ {
			run := uuid.NewString()
			fmt.Fprintf(progress, "run=%s mode=%s target=%d repetition=%d/%d\n", run, cfg.Load.Mode, qps, i, cfg.Load.Repetitions)
			var s report.Summary
			var err error
			if cfg.Workload.Mode == "eviction" || cfg.Workload.Mode == "ttl_window" {
				result.Eviction, s, err = c.eviction(ctx, run, enc, progress)
			} else {
				s, err = c.trial(ctx, run, qps, enc)
			}
			if err != nil {
				return nil, fmt.Errorf("run %s: %w", run, err)
			}
			s.Run, s.Repetition, s.TargetQPS = run, i, qps
			result.Trials = append(result.Trials, s)
			fmt.Fprintf(progress, "sent=%d dropped=%d late=%d success_qps=%.2f hit=%.2f%% errors=%.2f%% p99=%dus origin=%d violations=%v\n",
				s.Sent, s.Dropped, s.Late, s.Window.SuccessQPS, 100*s.HitFraction, 100*s.ErrorFraction, s.Latency.P99, s.Origin.Requests, s.Violations)
			if len(s.Violations) > 0 {
				result.Passed = false
			} else {
				rates = append(rates, s.Window.SuccessQPS)
			}
		}
		if qps > 0 && len(rates) == cfg.Load.Repetitions {
			slices.Sort(rates)
			n := len(rates)
			result.Best = &Capacity{
				Target: qps,
				Min:    rates[0], Median: (rates[(n-1)/2] + rates[n/2]) / 2, Max: rates[n-1],
				LowerBound: qps == steps[len(steps)-1],
			}
		}
	}
	return result, nil
}

func (c *client) trial(ctx context.Context, run string, qps int, series *json.Encoder) (report.Summary, error) {
	var s report.Summary
	cfg := c.cfg
	g := workload.New(cfg.Workload, cfg.Seed, run)
	if err := c.prepare(ctx, run, g); err != nil {
		return s, err
	}
	if cfg.Load.Settle > 0 {
		if _, err := c.phase(ctx, run, g, qps, cfg.Load.Settle, "settle", series); err != nil {
			return s, err
		}
	}
	return c.measure(ctx, run, g, qps, "measure", series)
}

func (c *client) phase(ctx context.Context, run string, g *workload.Generator, qps int, duration time.Duration, name string, series *json.Encoder) (report.Summary, error) {
	s, windows, err := c.load(ctx, g, qps, duration)
	if err != nil {
		return s, err
	}
	for i, w := range windows {
		if err := series.Encode(report.Interval{Run: run, Phase: name, Second: i, Window: w}); err != nil {
			return s, err
		}
	}
	return s, nil
}

func (c *client) measure(ctx context.Context, run string, g *workload.Generator, qps int, name string, series *json.Encoder) (report.Summary, error) {
	var s report.Summary
	before, err := c.snapshot(ctx)
	if err != nil {
		return s, err
	}
	metrics, err := c.metrics(ctx)
	if err != nil {
		return s, err
	}
	s, err = c.phase(ctx, run, g, qps, c.cfg.Load.Measure, name, series)
	if err != nil {
		return s, err
	}
	if name == "fill" {
		if err := waitForPublish(ctx); err != nil {
			return s, err
		}
	}
	after, err := c.snapshot(ctx)
	if err != nil {
		return s, err
	}
	diff, err := after.Since(before)
	if err != nil {
		return s, err
	}
	s.Evaluate(c.cfg, diff)
	s.Metrics, err = c.metrics(ctx)
	if err != nil {
		return s, err
	}
	for k, v := range metrics {
		if s.Metrics[k] < v {
			return s, fmt.Errorf("Tavern counter reset: %s", k)
		}
		s.Metrics[k] -= v
	}
	return s, nil
}

func (c *client) prepare(ctx context.Context, run string, g *workload.Generator) error {
	before, err := c.snapshot(ctx)
	if err != nil {
		return err
	}
	path := "/bench/" + run + "/probe"
	for i := range 2 {
		if i == 1 {
			if err := waitForPublish(ctx); err != nil {
				return err
			}
		}
		s := c.get(ctx, path, false, true, time.Time{})
		if s.Failure != "" || (i == 0 && s.Status != storage.CacheMiss.String()) || (i == 1 && !report.FullHit(s.Status)) {
			return fmt.Errorf("calibration at %s expected MISS then HIT, request %d got HTTP %d X-Cache %s failure=%q", c.cfg.Target.Dial, i+1, s.HTTP, s.Status, s.Failure)
		}
	}
	after, err := c.snapshot(ctx)
	if err != nil {
		return err
	}
	d, err := after.Since(before)
	if err != nil {
		return err
	}
	if d.Requests != 1 {
		return fmt.Errorf("calibration expected 1 origin request, got %d (check upstream and isolate the origin)", d.Requests)
	}
	if c.cfg.Workload.Warmup != "all_hot" || c.cfg.Workload.HotFraction == 0 {
		return nil
	}
	// Verify the entire hot set in a second pass to catch capacity eviction.
	for pass := range 2 {
		if pass == 1 {
			if err := waitForPublish(ctx); err != nil {
				return err
			}
		}
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(c.cfg.Load.MaxInflight)
		for id := range c.cfg.Workload.HotKeys {
			if groupCtx.Err() != nil {
				break
			}
			group.Go(func() error {
				s := c.get(groupCtx, g.Hot(id), false, true, time.Time{})
				if s.Failure != "" || (pass == 1 && !report.FullHit(s.Status)) {
					return fmt.Errorf("warmup pass %d key %d: HTTP %d X-Cache %s failure=%q", pass+1, id, s.HTTP, s.Status, s.Failure)
				}
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// The response body may reach the client before the async cache writer
// publishes its last chunk. Allow a short grace period outside timed phases.
func waitForPublish(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(20 * time.Millisecond):
		return nil
	}
}
