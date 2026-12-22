package runner

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/origin"
	"github.com/omalloc/tavern/internal/bench/workload"
	"github.com/omalloc/tavern/internal/protocol"
)

func testConfig(t *testing.T) *bench.Config {
	t.Helper()
	cfg, err := bench.LoadFile("../../../tests/benchmark/mixed.yaml")
	require.NoError(t, err)
	return cfg
}

func TestUnixRangeAndErrors(t *testing.T) {
	cfg := testConfig(t)
	cfg.Target.Dial = filepath.Join(t.TempDir(), "target.sock")
	cfg.Workload.Range = "bytes=7-333"
	ln, err := net.Listen("unix", cfg.Target.Dial)
	require.NoError(t, err)
	content := origin.New(cfg)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != cfg.Target.Host || r.Header.Get("Accept-Encoding") != "identity" {
			w.WriteHeader(400)
			return
		}
		w.Header().Set(protocol.ProtocolCacheStatusKey, "PART_HIT from node warm")
		switch r.URL.Path {
		case "/wrong":
			w.WriteHeader(206)
		case "/short":
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write([]byte("x"))
		case "/bad":
			_, _ = w.Write(make([]byte, 4096))
		case "/redirect":
			http.Redirect(w, r, "/bench/hot/1", http.StatusFound)
		default:
			content.ServeHTTP(w, r)
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	c := newClient(cfg)
	defer c.target.CloseIdleConnections()
	for _, tc := range []struct {
		path    string
		partial bool
		want    string
	}{
		{"/bench/hot/1", true, ""},
		{"/bench/hot/1", false, ""},
		{"/wrong", true, "content_range"},
		{"/short", false, "short_read"},
		{"/bad", false, "content"},
		{"/redirect", false, "http_status"},
	} {
		s := c.get(t.Context(), tc.path, tc.partial, true, time.Time{})
		require.Equal(t, tc.want, s.Failure, tc.path)
		require.Equal(t, "PART_HIT", s.Status)
	}
}

func TestOpenLoadDropsWhenFull(t *testing.T) {
	cfg := testConfig(t)
	cfg.Load.MaxInflight = 1
	cfg.Target.Timeout = 100 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	cfg.Target.Dial = srv.Listener.Addr().String()
	c := newClient(cfg)
	defer c.target.CloseIdleConnections()
	g := workload.New(cfg.Workload, cfg.Seed, "a")
	s, _, err := c.load(t.Context(), g, 1000, 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, int64(50), s.Planned)
	require.Equal(t, int64(1), s.Sent)
	require.Equal(t, int64(49), s.Dropped)
	require.Equal(t, s.Dropped, s.DroppedFull+s.DroppedLate)
	require.Equal(t, int64(1), s.Late)
	require.Equal(t, int64(1), s.Failures["timeout"])
	require.Zero(t, s.Window.SuccessQPS)
}

func TestLoadCancellation(t *testing.T) {
	cfg := testConfig(t)
	c := newClient(cfg)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := c.load(ctx, workload.New(cfg.Workload, cfg.Seed, "a"), 100, time.Hour)
	require.ErrorIs(t, err, context.Canceled)
}

func TestOriginMismatch(t *testing.T) {
	cfg := testConfig(t)
	s := httptest.NewServer(origin.New(cfg))
	defer s.Close()
	cfg.Origin.URL = s.URL
	cfg.Workload.Size++
	_, err := Run(t.Context(), cfg, io.Discard, io.Discard)
	require.ErrorContains(t, err, "origin settings differ")
}

func TestSlotArithmetic(t *testing.T) {
	for _, q := range []int64{3, 10000, 1000000} {
		d := 24 * time.Hour
		require.Equal(t, d, offset(slots(d, q), q))
	}
}
