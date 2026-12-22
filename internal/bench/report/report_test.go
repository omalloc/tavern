package report

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/origin"
)

func TestExpiryWrongPositions(t *testing.T) {
	// The counts match, but ID 1 expired instead of ID 2.
	x := Expiry{FirstID: 2, LastID: 2, CacheTimes: []int{2, 3600, 3600}}
	x.Compare([]int{0, 1, 2}, []string{"MISS", "HIT", "HIT"}, 2, 3600)
	require.Equal(t, 2, x.HeaderMismatches)
	require.Equal(t, 2, x.StatusMismatches)
}

func TestCacheClassification(t *testing.T) {
	for _, header := range []string{"HIT from host warm", " HOT_HIT\tfrom host"} {
		require.True(t, FullHit(Status(header)))
	}
	for _, header := range []string{"PART_HIT from host", "REVALIDATE_HIT", "PARENT_HIT", "MISS", "BYPASS", "HIT_OTHER", ""} {
		require.False(t, FullHit(Status(header)))
	}
	require.Equal(t, Unknown, Status("HIT_OTHER"))
}

func TestWindowAndCohort(t *testing.T) {
	start := time.Now()
	c := New(start, 2*time.Second, 50*time.Millisecond)
	for i, status := range []string{"HIT", "HOT_HIT", "PART_HIT", "BYPASS", "MISS", "HIT"} {
		v := Sample{Status: status, Elapsed: time.Millisecond, Bytes: 100, Finished: start.Add(time.Duration(i) * 400 * time.Millisecond)}
		if i == 5 {
			v.Failure = "short_read"
			v.Elapsed = time.Second
		}
		c.Add(v)
	}
	s, windows := c.Finish(2*time.Second, 8, 3)
	s.Evaluate(&bench.Config{Checks: bench.Checks{MinSent: 1, MaxError: 0.01}}, origin.Counters{Requests: 7, Bytes: 900})
	require.Equal(t, int64(2), s.Dropped)
	require.Equal(t, int64(1), s.Late)
	require.Equal(t, int64(5), s.Success)
	require.Equal(t, 2.5, s.Window.SuccessQPS)
	require.Equal(t, int64(2), s.Window.Hits)
	require.Equal(t, 0.4, s.HitFraction)
	require.Equal(t, -0.5, *s.Saved)
	require.Greater(t, *s.OriginRatio, 1.0)
	require.ElementsMatch(t, []string{"max_p99", "min_sent_fraction", "max_error_fraction"}, s.Violations)
	require.Equal(t, 3.0, windows[0].SuccessQPS)
	require.Equal(t, 2.0, windows[1].SuccessQPS)
}

func TestHistogramBounds(t *testing.T) {
	for _, v := range []time.Duration{0, 1, 63 * time.Microsecond, 64 * time.Microsecond, 3500 * time.Microsecond, time.Second, math.MaxInt64} {
		var h histogram
		h.add(v)
		us := h.quantile(99)
		require.GreaterOrEqual(t, us, int64(v/time.Microsecond))
		require.LessOrEqual(t, float64(us), math.Ceil(float64(v)/1000)*1.032)
	}
}

func TestInflightAcrossIntervals(t *testing.T) {
	start := time.Now()
	c := New(start, 2*time.Second, 0)
	for _, end := range []time.Duration{1300 * time.Millisecond, 2100 * time.Millisecond} {
		c.Add(Sample{Status: "HIT", Finished: start.Add(end), Elapsed: end - 200*time.Millisecond})
	}
	s, windows := c.Finish(2*time.Second, 2, 2)
	s.Evaluate(&bench.Config{Checks: bench.Checks{MinWindowSuccess: 0.99}}, origin.Counters{})
	require.Equal(t, int64(2), windows[0].Sent)
	require.Equal(t, int64(2), windows[0].Inflight)
	require.Equal(t, int64(1), windows[1].Inflight)
	require.Equal(t, s.Late, windows[1].Inflight)
	require.Equal(t, []string{"min_window_success_fraction"}, s.Violations)
}
