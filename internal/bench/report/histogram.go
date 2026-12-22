package report

import (
	"math/bits"
	"time"
)

// Keep six significant bits of each microsecond value. Quantiles use the
// bucket upper bound (at most 1/32 relative error above 64 us).
type histogram struct {
	buckets [32 * 50]int64
	count   int64
}

func (h *histogram) add(d time.Duration) {
	us := uint64(d / time.Microsecond)
	if d%time.Microsecond != 0 {
		us++
	}
	shift := max(0, bits.Len64(us)-6)
	h.buckets[32*shift+int(us>>shift)]++
	h.count++
}

func (h *histogram) quantile(percent int64) int64 {
	if h.count == 0 {
		return 0
	}
	n := (percent*h.count + 99) / 100
	for i, v := range h.buckets {
		n -= v
		if n <= 0 {
			shift := max(0, i/32-1)
			return int64((i-shift*32+1)<<shift) - 1
		}
	}
	return 0
}

type Latency struct {
	Samples int64 `json:"samples"`
	P50     int64 `json:"p50_us"`
	P95     int64 `json:"p95_us"`
	P99     int64 `json:"p99_us"`
}

func (h *histogram) summary() Latency {
	return Latency{Samples: h.count, P50: h.quantile(50), P95: h.quantile(95), P99: h.quantile(99)}
}
