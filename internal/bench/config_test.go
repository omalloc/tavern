package bench

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScenarios(t *testing.T) {
	for _, file := range []string{"mixed", "verify", "zipf", "collapse", "range", "eviction", "ttl-window"} {
		_, err := LoadFile("../../tests/benchmark/" + file + ".yaml")
		require.NoError(t, err)
	}
}

func TestInvalidTTLWindow(t *testing.T) {
	for _, edit := range []func(*Config){
		func(c *Config) { c.Origin.Window.Start = -1 },
		func(c *Config) { c.Origin.Window.End = 101 },
		func(c *Config) { c.Origin.Window.End = c.Origin.Window.Start },
		func(c *Config) { c.Origin.Window.Start, c.Origin.Window.End = 0, 100 },
		func(c *Config) { c.Load.Requests = 1 },
		func(c *Config) { c.Origin.Window.Seconds = 0 },
		func(c *Config) { c.Origin.Window.Seconds = c.Origin.MaxAge },
		func(c *Config) { c.Checks.ResidentObjects++ },
		func(c *Config) { c.Workload.Mode = "eviction" },
	} {
		c, err := LoadFile("../../tests/benchmark/ttl-window.yaml")
		require.NoError(t, err)
		edit(c)
		require.Error(t, c.Validate())
	}
}

func TestInvalidScenario(t *testing.T) {
	for _, edit := range []func(*Config){
		func(c *Config) { c.Target.Dial = "bad" },
		func(c *Config) { c.Origin.URL = "http://localhost:1234/path" },
		func(c *Config) { c.Load.MaxInflight = 0 },
		func(c *Config) { c.Load.Steps = []int{100, 50} },
		func(c *Config) { c.Checks.Sample = 1.01 },
		func(c *Config) { c.Workload.Range = "bytes=10-20,30-40" },
		func(c *Config) { c.Workload.Range = "bytes=4096-" },
		func(c *Config) { c.Workload.Warmup = "" },
		func(c *Config) { c.Workload.Mode = "zipf" },
	} {
		c, err := LoadFile("../../tests/benchmark/mixed.yaml")
		require.NoError(t, err)
		edit(c)
		require.Error(t, c.Validate())
	}
	path := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(path, []byte("load:\n  typo: true\n"), 0600))
	_, err := LoadFile(path)
	require.ErrorContains(t, err, "typo")
}
