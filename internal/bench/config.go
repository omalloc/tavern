// Package bench defines the scenario shared by tbench and the test origin.
package bench

import (
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/omalloc/tavern/pkg/x/http/rangecontrol"
)

type Config struct {
	Seed     uint64   `json:"seed" yaml:"seed"`
	Target   Target   `json:"target" yaml:"target"`
	Workload Workload `json:"workload" yaml:"workload"`
	Origin   Origin   `json:"origin" yaml:"origin"`
	Load     Load     `json:"load" yaml:"load"`
	Checks   Checks   `json:"checks" yaml:"checks"`
}

type Target struct {
	Dial    string        `json:"dial" yaml:"dial"`
	Host    string        `json:"host" yaml:"host"`
	Timeout time.Duration `json:"timeout" yaml:"timeout"`
	Metrics bool          `json:"metrics" yaml:"metrics"`
}

type Workload struct {
	Mode        string  `json:"mode" yaml:"mode"`
	Method      string  `json:"method" yaml:"method"`
	HotKeys     int     `json:"hot_keys" yaml:"hot_keys"`
	HotFraction float64 `json:"hot_fraction" yaml:"hot_fraction"`
	ColdKeys    string  `json:"cold_keys" yaml:"cold_keys"`
	Size        int64   `json:"size_bytes" yaml:"size_bytes"`
	Warmup      string  `json:"warmup" yaml:"warmup"`
	Objects     uint64  `json:"objects" yaml:"objects"`
	Exponent    float64 `json:"exponent" yaml:"exponent"`
	Range       string  `json:"range" yaml:"range"`
}

type Origin struct {
	URL     string        `json:"url" yaml:"url"`
	MaxAge  int           `json:"max_age_seconds" yaml:"max_age_seconds"`
	Delay   time.Duration `json:"delay" yaml:"delay"`
	Version uint32        `json:"version" yaml:"version"`
	Window  TTLWindow     `json:"ttl_window,omitzero" yaml:"ttl_window"`
}

// TTLWindow describes a half-open interval of zero-based object positions.
type TTLWindow struct {
	Start   int `json:"start_percent" yaml:"start_percent"`
	End     int `json:"end_percent" yaml:"end_percent"`
	Seconds int `json:"seconds" yaml:"seconds"`
}

func (w TTLWindow) Bounds(n int64) (int64, int64) {
	return n * int64(w.Start) / 100, n * int64(w.End) / 100
}

type Load struct {
	Mode        string        `json:"mode" yaml:"mode"`
	Steps       []int         `json:"qps_steps" yaml:"qps_steps"`
	Settle      time.Duration `json:"settle" yaml:"settle"`
	Measure     time.Duration `json:"measure" yaml:"measure"`
	Requests    int64         `json:"requests" yaml:"requests"`
	MaxInflight int           `json:"max_inflight" yaml:"max_inflight"`
	MaxLag      time.Duration `json:"max_schedule_lag" yaml:"max_schedule_lag"`
	Repetitions int           `json:"repetitions" yaml:"repetitions"`
}

type Checks struct {
	MinSent          float64       `json:"min_sent_fraction" yaml:"min_sent_fraction"`
	MinWindowSuccess float64       `json:"min_window_success_fraction" yaml:"min_window_success_fraction"`
	MaxError         float64       `json:"max_error_fraction" yaml:"max_error_fraction"`
	MaxP99           time.Duration `json:"max_p99" yaml:"max_p99"`
	HitDeviation     *float64      `json:"max_hit_deviation_pp" yaml:"max_hit_deviation_pp"`
	Sample           float64       `json:"body_sample_fraction" yaml:"body_sample_fraction"`
	OriginRequests   *int64        `json:"origin_requests" yaml:"origin_requests"`
	ResidentObjects  int64         `json:"resident_objects,omitempty" yaml:"resident_objects"`
}

func LoadFile(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &Config{
		Seed:     42,
		Target:   Target{Timeout: 3 * time.Second},
		Workload: Workload{Method: "GET", ColdKeys: "unique", Exponent: 1.1},
		Origin:   Origin{URL: "http://127.0.0.1:18081", MaxAge: 3600, Version: 1},
		Load:     Load{Mode: "open", Repetitions: 1, MaxInflight: 128, MaxLag: 2 * time.Millisecond},
		Checks:   Checks{MinSent: 0.99, Sample: 0.01},
	}
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(c); err != nil {
		return nil, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("expected a single YAML document")
	}
	return c, c.Validate()
}

func fraction(x float64) bool { return x >= 0 && x <= 1 }

func (c *Config) Validate() error {
	t, w, o, l, k := c.Target, c.Workload, c.Origin, c.Load, c.Checks
	if !strings.HasPrefix(t.Dial, "/") {
		if _, _, err := net.SplitHostPort(t.Dial); err != nil {
			return fmt.Errorf("target.dial must be host:port or an absolute socket path: %w", err)
		}
	}
	if u, err := url.Parse("http://" + t.Host); err != nil || u.Hostname() == "" || u.Host != t.Host || t.Timeout <= 0 {
		return fmt.Errorf("invalid target.host or target.timeout")
	}
	if u, err := url.Parse(o.URL); err != nil || u.Scheme != "http" || u.Hostname() == "" || u.Port() == "" || o.URL != "http://"+u.Host || o.MaxAge <= 0 || o.Delay < 0 || o.Version == 0 {
		return fmt.Errorf("origin requires http://host:port, positive version and TTL, nonnegative delay")
	}
	if w.Size <= 0 || w.Method != "GET" || w.ColdKeys != "unique" || !fraction(w.HotFraction) {
		return fmt.Errorf("expected GET, positive size_bytes, unique cold_keys and hot_fraction in [0,1]")
	}
	if w.Range != "" {
		ranges, err := rangecontrol.Parse(w.Range, uint64(w.Size))
		if err != nil || len(ranges) != 1 || strings.Contains(w.Range, ",") || ranges[0].Length() <= 0 || ranges[0].End >= w.Size {
			return fmt.Errorf("workload.range must select a single range within the object")
		}
	}
	if w.Mode != "ttl_window" && o.Window != (TTLWindow{}) {
		return fmt.Errorf("origin.ttl_window requires workload.mode: ttl_window")
	}
	if w.Mode != "eviction" && w.Mode != "ttl_window" && k.ResidentObjects != 0 {
		return fmt.Errorf("resident_objects requires eviction or ttl_window")
	}
	switch w.Mode {
	case "eviction", "ttl_window":
		if l.Mode != "count" || l.Repetitions != 1 || !t.Metrics {
			return fmt.Errorf("%s requires metrics and one count trial", w.Mode)
		}
		if w.Mode == "eviction" && (k.ResidentObjects <= 0 || k.ResidentObjects >= l.Requests) {
			return fmt.Errorf("eviction requires 0 < resident_objects < requests")
		}
		if w.Range != "" || w.HotKeys != 0 || w.HotFraction != 0 || w.Warmup != "" || w.Objects != 0 || k.HitDeviation != nil {
			return fmt.Errorf("%s uses one full object per request without hot keys or warmup", w.Mode)
		}
		if w.Mode == "ttl_window" {
			window := o.Window
			if window.Start < 0 || window.Start >= window.End || window.End > 100 || window.Seconds <= 0 || window.Seconds >= o.MaxAge {
				return fmt.Errorf("ttl_window requires 0 <= start_percent < end_percent <= 100 and 0 < seconds < max_age_seconds")
			}
			start, end := window.Bounds(l.Requests)
			if end-start <= 0 || end-start >= l.Requests {
				return fmt.Errorf("ttl_window must leave at least one short-lived and one long-lived object")
			}
			if (k.ResidentObjects != 0 && k.ResidentObjects != l.Requests-(end-start)) || (k.OriginRequests != nil && *k.OriginRequests != end-start) {
				return fmt.Errorf("ttl_window expects %d resident objects and %d probe origin requests", l.Requests-(end-start), end-start)
			}
		}
	case "fixed_mix":
		if w.HotKeys < 0 || (w.HotFraction > 0 && (w.HotKeys == 0 || w.Warmup != "all_hot")) || (w.Warmup != "" && w.Warmup != "all_hot") {
			return fmt.Errorf("fixed_mix with hot requests requires hot_keys > 0 and warmup: all_hot")
		}
	case "uniform", "zipf":
		if w.Objects == 0 || w.Warmup != "" || w.HotKeys != 0 || w.HotFraction != 0 || k.HitDeviation != nil || (w.Mode == "zipf" && (!(w.Exponent > 1) || math.IsInf(w.Exponent, 0))) {
			return fmt.Errorf("natural workloads require objects > 0, zipf exponent > 1 and no fixed hot set or hit target")
		}
	default:
		return fmt.Errorf("unknown workload.mode %q", w.Mode)
	}
	if l.MaxInflight <= 0 || l.MaxInflight > 65536 || l.Repetitions <= 0 || l.Settle < 0 {
		return fmt.Errorf("invalid max_inflight (1..65536), repetitions or settle")
	}
	switch l.Mode {
	case "open":
		if l.Measure <= 0 || len(l.Steps) == 0 || l.Requests != 0 || l.MaxLag <= 0 {
			return fmt.Errorf("open load requires positive measure, qps_steps and max_schedule_lag, without requests")
		}
		for i, q := range l.Steps {
			if q <= 0 || q > 1e9 || (i > 0 && q <= l.Steps[i-1]) || l.Measure.Seconds()*float64(q) < 1 {
				return fmt.Errorf("qps_steps must be increasing, each with at least one request per measure window")
			}
		}
	case "count":
		if l.Requests <= 0 || len(l.Steps) != 0 || l.Measure != 0 || l.Settle != 0 {
			return fmt.Errorf("count load requires requests without qps_steps, measure or settle")
		}
	default:
		return fmt.Errorf("unknown load.mode %q", l.Mode)
	}
	if !fraction(k.MinSent) || !fraction(k.MinWindowSuccess) || !fraction(k.MaxError) || !fraction(k.Sample) || k.MaxP99 < 0 ||
		(k.HitDeviation != nil && !fraction(*k.HitDeviation/100)) || (k.OriginRequests != nil && *k.OriginRequests < 0) {
		return fmt.Errorf("invalid checks thresholds")
	}
	return nil
}
