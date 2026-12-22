// Package report aggregates the responses for one measurement window.
package report

import (
	"math"
	"strings"
	"time"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/origin"
)

const Unknown = "UNKNOWN"

var statuses = map[string]bool{
	storage.CacheHit.String(): true, storage.CacheHotHit.String(): true,
	storage.CachePartHit.String(): true, storage.CachePartMiss.String(): true,
	storage.CacheRevalidateHit.String(): true, storage.CacheRevalidateMiss.String(): true,
	storage.CacheParentHit.String(): true, storage.CacheMiss.String(): true, storage.BYPASS.String(): true,
}

func Status(header string) string {
	fields := strings.Fields(header)
	if len(fields) > 0 && statuses[fields[0]] {
		return fields[0]
	}
	return Unknown
}

func FullHit(status string) bool {
	return status == storage.CacheHit.String() || status == storage.CacheHotHit.String()
}

type Sample struct {
	Finished                         time.Time
	Elapsed, Delay, Connection, TTFB time.Duration
	Status, Failure                  string
	HTTP                             int
	CacheSeconds                     int
	Bytes                            int64
	Checked                          bool
}

type Window struct {
	Duration   float64 `json:"seconds"`
	Sent       int64   `json:"sent"`
	Inflight   int64   `json:"inflight_at_end"`
	Completed  int64   `json:"completed"`
	Success    int64   `json:"success"`
	Hits       int64   `json:"hits"`
	Bytes      int64   `json:"bytes"`
	SuccessQPS float64 `json:"success_qps"`
	MiBPerSec  float64 `json:"mib_per_second"`
}

func (w *Window) add(s Sample) {
	w.Completed++
	w.Bytes += s.Bytes
	if s.Failure == "" {
		w.Success++
		if FullHit(s.Status) {
			w.Hits++
		}
	}
}

func (w *Window) finish(d time.Duration) {
	w.Duration = d.Seconds()
	w.SuccessQPS = float64(w.Success) / w.Duration
	w.MiBPerSec = float64(w.Bytes) / (1 << 20) / w.Duration
}

type Interval struct {
	Run    string `json:"run"`
	Phase  string `json:"phase"`
	Second int    `json:"second"`
	Window
}

// Summary includes the complete cohort issued in the measurement phase.
// Window counts only requests completed before its deadline.
type Summary struct {
	Run           string             `json:"run"`
	TargetQPS     int                `json:"target_qps,omitempty"`
	Repetition    int                `json:"repetition"`
	Planned       int64              `json:"planned"`
	Sent          int64              `json:"sent"`
	Dropped       int64              `json:"dropped"`
	DroppedFull   int64              `json:"dropped_inflight_limit"`
	DroppedLate   int64              `json:"dropped_schedule_lag"`
	Late          int64              `json:"late"`
	PeakInflight  int64              `json:"peak_inflight"`
	SentFraction  float64            `json:"sent_fraction"`
	SentQPS       float64            `json:"sent_qps"`
	Window        Window             `json:"window"`
	Success       int64              `json:"success"`
	HitFraction   float64            `json:"hit_fraction"`
	ErrorFraction float64            `json:"error_fraction"`
	BodyChecks    int64              `json:"body_checks"`
	Bytes         int64              `json:"bytes"`
	Cache         map[string]int64   `json:"cache"`
	HTTP          map[int]int64      `json:"http"`
	Failures      map[string]int64   `json:"failures"`
	Latency       Latency            `json:"latency"`
	ByCache       map[string]Latency `json:"latency_by_cache"`
	TTFB          Latency            `json:"ttfb"`
	Delay         Latency            `json:"schedule_delay"`
	Connection    Latency            `json:"connection_wait"`
	FromPlan      Latency            `json:"planned_to_completion"`
	Origin        origin.Counters    `json:"origin"`
	OriginRatio   *float64           `json:"origin_request_ratio"`
	Saved         *float64           `json:"origin_bytes_saved_fraction"`
	Metrics       map[string]float64 `json:"tavern_delta,omitempty"`
	Violations    []string           `json:"violations,omitempty"`
}

type Collector struct {
	s                                       Summary
	total, ttfb, delay, connection, planned histogram
	group                                   map[string]*histogram
	seconds                                 []Window
	start                                   time.Time
	duration                                time.Duration
	hits, slow                              int64
	limit                                   time.Duration
}

func New(start time.Time, duration, limit time.Duration) *Collector {
	return &Collector{start: start, duration: duration, limit: limit,
		s:     Summary{Cache: map[string]int64{}, HTTP: map[int]int64{}, Failures: map[string]int64{}, ByCache: map[string]Latency{}},
		group: map[string]*histogram{}}
}

// Add is called by a single consumer. Retain counts per second, never a slice
// of individual requests. Quantiles are computed over all samples in the run.
func (c *Collector) Add(v Sample) {
	s := &c.s
	s.Sent++
	s.Bytes += v.Bytes
	if v.HTTP != 0 {
		s.HTTP[v.HTTP]++
	}
	if v.Checked {
		s.BodyChecks++
	}
	if v.Failure != "" {
		s.Failures[v.Failure]++
	} else {
		s.Success++
		s.Cache[v.Status]++
		if FullHit(v.Status) {
			c.hits++
		}
	}
	c.total.add(v.Elapsed)
	c.delay.add(v.Delay)
	c.planned.add(v.Delay + v.Elapsed)
	if v.TTFB > 0 {
		c.ttfb.add(v.TTFB)
	}
	if v.Connection > 0 {
		c.connection.add(v.Connection)
	}
	if v.Elapsed > c.limit {
		c.slow++
	}
	if c.group[v.Status] == nil {
		c.group[v.Status] = new(histogram)
	}
	c.group[v.Status].add(v.Elapsed)

	// A completion can belong to a later interval than its start. Account
	// for both independently so long-running requests show up as backlog.
	elapsed := v.Finished.Sub(c.start)
	issued := max(0, elapsed-v.Elapsed)
	if c.duration > 0 {
		issued = min(issued, c.duration-1)
	}
	c.interval(issued).Sent++
	s.Window.Sent++
	if c.duration > 0 && elapsed >= c.duration {
		s.Late++
		return
	}
	c.interval(elapsed).add(v)
	s.Window.add(v)
}

func (c *Collector) interval(elapsed time.Duration) *Window {
	second := int(elapsed / time.Second)
	for len(c.seconds) <= second {
		c.seconds = append(c.seconds, Window{})
	}
	return &c.seconds[second]
}

func (c *Collector) Finish(duration time.Duration, planned, peak int64) (Summary, []Window) {
	s := c.s
	s.Planned = planned
	s.PeakInflight = peak
	s.Dropped = planned - s.Sent
	s.Window.Inflight = s.Late
	s.Window.finish(duration)
	s.SentQPS = float64(s.Sent) / duration.Seconds()
	if planned > 0 {
		s.SentFraction = float64(s.Sent) / float64(planned)
	}
	if s.Sent > 0 {
		s.ErrorFraction = float64(s.Sent-s.Success) / float64(s.Sent)
	}
	if s.Success > 0 {
		s.HitFraction = float64(c.hits) / float64(s.Success)
	}
	s.Latency = c.total.summary()
	s.TTFB = c.ttfb.summary()
	s.Delay = c.delay.summary()
	s.Connection = c.connection.summary()
	s.FromPlan = c.planned.summary()
	for status, h := range c.group {
		s.ByCache[status] = h.summary()
	}
	// Use exact counts for the P99 gate, independent of histogram rounding.
	if c.limit > 0 && c.slow*100 > s.Sent {
		s.Violations = append(s.Violations, "max_p99")
	}
	var inflight int64
	for t := time.Duration(0); t < duration; t += time.Second {
		w := c.interval(t)
		inflight += w.Sent - w.Completed
		w.Inflight = inflight
		w.finish(min(time.Second, duration-t))
	}
	return s, c.seconds
}

func (s *Summary) Evaluate(config *bench.Config, upstream origin.Counters) {
	s.Origin = upstream
	if s.Sent > 0 {
		r := float64(upstream.Requests) / float64(s.Sent)
		s.OriginRatio = &r
	}
	if s.Bytes > 0 {
		r := 1 - float64(upstream.Bytes)/float64(s.Bytes)
		s.Saved = &r
	}
	check := func(failed bool, name string) {
		if failed {
			s.Violations = append(s.Violations, name)
		}
	}
	k := config.Checks
	check(s.Window.Success == 0, "no_success_in_window")
	check(s.SentFraction < k.MinSent, "min_sent_fraction")
	check(float64(s.Window.Success) < float64(s.Planned)*k.MinWindowSuccess, "min_window_success_fraction")
	check(s.ErrorFraction > k.MaxError, "max_error_fraction")
	check(s.Cache[Unknown] > 0, "unknown_cache_status")
	check(s.Failures["content"] > 0, "content")
	check(k.HitDeviation != nil && math.Abs(s.HitFraction-config.Workload.HotFraction)*100 > *k.HitDeviation+1e-9, "max_hit_deviation_pp")
	check(k.OriginRequests != nil && upstream.Requests != *k.OriginRequests, "origin_requests")
}
