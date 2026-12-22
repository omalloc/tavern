package benchmark_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/omalloc/proxy/selector"
	"github.com/omalloc/proxy/selector/once"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	pluginv1 "github.com/omalloc/tavern/api/defined/v1/plugin"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/origin"
	"github.com/omalloc/tavern/internal/bench/report"
	"github.com/omalloc/tavern/internal/bench/runner"
	"github.com/omalloc/tavern/plugin/qs"
	"github.com/omalloc/tavern/proxy"
	"github.com/omalloc/tavern/server"
	"github.com/omalloc/tavern/storage"
)

// Exercise the real cache, proxy, client and origin on ephemeral ports. This
// correctness test never assumes a minimum QPS on shared CI machines.
func runScenario(t *testing.T, cfg *bench.Config, name string, series io.Writer) *runner.Result {
	t.Helper()
	up := httptest.NewUnstartedServer(nil)
	cfg.Origin.URL = "http://" + up.Listener.Addr().String()
	up.Config.Handler = origin.New(cfg)
	up.Start()
	defer up.Close()

	data, err := os.ReadFile(name)
	require.NoError(t, err)
	var bc conf.Bootstrap
	require.NoError(t, yaml.Unmarshal(data, &bc))
	var plugins []pluginv1.Plugin
	if cfg.Workload.Mode == "eviction" || cfg.Workload.Mode == "ttl_window" {
		b := bc.Storage.Buckets[0]
		if cfg.Workload.Mode == "ttl_window" {
			require.Equal(t, 200000, b.MaxObjectLimit)
			bc.Storage.Buckets[0].MaxObjectLimit = 2 * int(cfg.Load.Requests)
		} else {
			require.Equal(t, 70000, b.MaxObjectLimit)
			bc.Storage.Buckets[0].MaxObjectLimit = int(cfg.Checks.ResidentObjects)
		}
		q, err := qs.NewQsPlugin(bc.Plugin[0], log.NewHelper(log.DefaultLogger))
		require.NoError(t, err)
		plugins = append(plugins, q)
	}
	store, err := storage.New(bc.Storage, log.DefaultLogger)
	require.NoError(t, err)
	defer storage.SetDefault(storage.Current())
	defer proxy.SetDefault(proxy.GetProxy())
	storage.SetDefault(store)
	proxy.SetDefault(proxy.New(proxy.WithSelector(once.New()), proxy.WithInitialNodes([]selector.Node{
		selector.NewNode("http", up.Listener.Addr().String(), nil),
	})))
	srv := server.NewServer(nil, &bc, plugins).(*server.HTTPServer)
	defer srv.Stop(context.Background())
	edge := httptest.NewServer(srv.Handler)
	defer edge.Close()
	cfg.Target.Dial = edge.Listener.Addr().String()

	r, err := runner.Run(t.Context(), cfg, io.Discard, series)
	require.NoError(t, err)
	require.Len(t, r.Trials, 1)
	return r
}

func TestSerialAccounting(t *testing.T) {
	cfg, err := bench.LoadFile("verify.yaml")
	require.NoError(t, err)
	var series bytes.Buffer
	r := runScenario(t, cfg, "tavern.yaml", &series)
	s := r.Trials[0]
	require.True(t, r.Passed, "%+v", s)
	require.Equal(t, map[string]int64{"HIT": 900, "MISS": 100}, s.Cache)
	require.Equal(t, int64(100), s.Origin.Requests)
	require.Equal(t, int64(409600), s.Origin.Bytes)
	require.Equal(t, 0.9, *s.Saved)
	require.Equal(t, int64(1000), s.BodyChecks)
	require.Equal(t, 900.0, s.Metrics[`tr_tavern_cache_requests_total{cache_status="HIT",store_type="warm"}`])
	var completed int64
	for d := json.NewDecoder(&series); d.More(); {
		var interval report.Interval
		require.NoError(t, d.Decode(&interval))
		require.Equal(t, s.Run, interval.Run)
		require.Equal(t, "measure", interval.Phase)
		completed += interval.Success
	}
	require.Equal(t, s.Window.Success, completed)
}

func TestEvictionAccounting(t *testing.T) {
	cfg, err := bench.LoadFile("eviction.yaml")
	require.NoError(t, err)
	require.Equal(t, int64(100000), cfg.Load.Requests)
	require.Equal(t, int64(70000), cfg.Checks.ResidentObjects)
	// Scale the fixture down and serialize writes so the oldest IDs are deterministic.
	cfg.Load.Requests, cfg.Load.MaxInflight, cfg.Checks.ResidentObjects = 100, 1, 70
	r := runScenario(t, cfg, "tavern-eviction.yaml", io.Discard)
	require.True(t, r.Passed, "%+v", r.Trials[0])
	e := r.Eviction
	require.Equal(t, int64(100), e.Fill.Cache["MISS"])
	require.Equal(t, int64(30), e.Evicted)
	require.Equal(t, int64(70), e.AfterFill)
	require.Equal(t, e.AfterFill, e.AfterProbe)
	require.Equal(t, int64(30), r.Trials[0].Origin.Requests)
	require.Equal(t, 0.7, r.Trials[0].HitFraction)
	dir := t.TempDir()
	require.NoError(t, e.WriteFiles(dir, r.Passed))
	data, err := os.ReadFile(filepath.Join(dir, "objects.csv"))
	require.NoError(t, err)
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 101)
	ids := map[string]bool{}
	for i, row := range rows[1:] {
		require.Equal(t, strconv.Itoa(i+1), row[0])
		require.False(t, ids[row[1]])
		ids[row[1]] = true
		if i < 30 {
			require.Equal(t, "MISS", row[2])
		} else {
			require.Equal(t, "HIT", row[2])
		}
	}
	svg, err := os.ReadFile(filepath.Join(dir, "eviction.svg"))
	require.NoError(t, err)
	require.Equal(t, 100, bytes.Count(svg, []byte("h0")))
}

func TestTTLWindow(t *testing.T) {
	cfg, err := bench.LoadFile("ttl-window.yaml")
	require.NoError(t, err)
	require.Equal(t, int64(100000), cfg.Load.Requests)
	require.Zero(t, cfg.Checks.ResidentObjects)
	cfg.Load.Requests, cfg.Origin.Window.Seconds = 100, 1
	r := runScenario(t, cfg, "tavern-ttl-window.yaml", io.Discard)
	e := r.Eviction
	require.True(t, r.Passed, "%+v %+v", r.Trials[0], e.Expiry)
	require.Equal(t, int64(100), e.AfterFill)
	require.Equal(t, e.AfterFill, e.Expiry.AfterWait)
	require.Equal(t, int64(70), e.AfterProbe)
	require.Zero(t, e.Evicted)
	require.Equal(t, int64(30), e.Expiry.Expired)
	require.Equal(t, int64(30), r.Trials[0].Origin.Requests)
	require.Equal(t, 0.7, r.Trials[0].HitFraction)

	dir := t.TempDir()
	require.NoError(t, e.WriteFiles(dir, r.Passed))
	data, err := os.ReadFile(filepath.Join(dir, "objects.csv"))
	require.NoError(t, err)
	rows, err := csv.NewReader(bytes.NewReader(data)).ReadAll()
	require.NoError(t, err)
	require.Len(t, rows, 101)
	for i, row := range rows[1:] {
		id := strconv.Itoa(i + 1)
		status, ttl := "HIT", "3600"
		if i >= 60 && i < 90 {
			status, ttl = "MISS", "1"
		}
		require.Equal(t, []string{id, id, status, ttl}, row)
	}
	svg, err := os.ReadFile(filepath.Join(dir, "ttl-window.svg"))
	require.NoError(t, err)
	require.Contains(t, string(svg), "缓存命中与过期")
	require.Equal(t, 100, bytes.Count(svg, []byte("h0")))
}
