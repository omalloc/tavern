package workload

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/internal/bench"
)

func TestQuotaAndDistinctColdPaths(t *testing.T) {
	for _, frac := range []float64{0, 0.825, 0.9, 1} {
		w := bench.Workload{Mode: "fixed_mix", HotKeys: 100, HotFraction: frac}
		a, b := New(w, 42, "round"), New(w, 42, "round")
		cold := map[string]bool{}
		hot := 0
		for range 1000 {
			path := a.Next()
			require.Equal(t, path, b.Next())
			if strings.Contains(path, "/cold/") {
				require.False(t, cold[path])
				cold[path] = true
			} else {
				hot++
			}
		}
		require.Equal(t, int(1000*frac), hot)
	}
}

func TestNaturalDistributions(t *testing.T) {
	for _, mode := range []string{"uniform", "zipf"} {
		w := bench.Workload{Mode: mode, Objects: 20, Exponent: 1.1}
		a, b := New(w, 42, "a"), New(w, 42, "b")
		seen := map[string]int{}
		for range 10000 {
			path := a.Next()
			require.Equal(t, strings.Replace(path, "/a/", "/b/", 1), b.Next())
			seen[path]++
		}
		require.Len(t, seen, 20)
		if mode == "zipf" {
			require.Greater(t, seen["/bench/a/object/0"], 2000)
		}
	}
}
