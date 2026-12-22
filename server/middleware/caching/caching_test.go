package caching

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	configv1 "github.com/omalloc/tavern/api/defined/v1/middleware"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/proxy"
	"github.com/omalloc/tavern/storage"
)

func TestCacheBypassOnClose(t *testing.T) {
	s, err := storage.New(&conf.Storage{
		Driver: "native", DBType: "pebble", DBPath: ".indexdb",
		DirAware: &conf.DirAware{},
		Buckets:  []*conf.Bucket{{Path: t.TempDir()}},
	}, log.DefaultLogger)
	require.NoError(t, err)
	defer storage.SetDefault(storage.Current())
	defer proxy.SetDefault(proxy.GetProxy())
	storage.SetDefault(s)
	upstream := &http.Response{StatusCode: 200, Header: http.Header{
		"Cache-Control": {"max-age=600"}, "Content-Length": {"12"},
	}}
	proxy.SetDefault(fileChangeProxy{resp: upstream})
	mw, cleanup, err := Middleware(&configv1.Middleware{Options: map[string]any{"slice_size": 4, "async_flush_chunk": true}})
	require.NoError(t, err)
	defer cleanup()
	rt := mw(nil)
	for _, status := range []string{"MISS", "BYPASS"} {
		upstream.Body = io.NopCloser(strings.NewReader("hello tavern"))
		resp, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/file", nil))
		require.NoError(t, err)
		// The first response still has pending chunk writes when the index closes.
		if status == "MISS" {
			require.NoError(t, s.Close())
		}
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, err)
		require.Equal(t, "hello tavern", string(body))
		require.Equal(t, status, strings.Fields(resp.Header.Get(protocol.ProtocolCacheStatusKey))[0])
	}
}

func TestNewObjectIDFromRequest(t *testing.T) {
	const origin = "http://origin.example/file?token=abc"
	const storeURL = "http://cache.example/file?v=2"
	for _, tc := range []struct {
		override     string
		includeQuery bool
		want         string
	}{
		{storeURL, true, storeURL},
		{storeURL, false, storeURL},
		{"", true, origin},
		{"", false, "http://origin.example/file"},
	} {
		req := httptest.NewRequest(http.MethodGet, origin, nil)
		if tc.override != "" {
			req.Header.Set(protocol.InternalStoreUrl, tc.override)
		}
		id, err := newObjectIDFromRequest(req, "gzip", tc.includeQuery)
		if err != nil {
			t.Fatal(err)
		}
		if id.Path() != tc.want || id.Ext() != "gzip" {
			t.Errorf("override=%q includeQuery=%t: got (%q, %q), want (%q, gzip)", tc.override, tc.includeQuery, id.Path(), id.Ext(), tc.want)
		}
	}
}

func BenchmarkWithPooling(b *testing.B) {
	for i := 0; i < b.N; i++ {
		c := cachingPool.Get().(*Caching)
		c.reset()
	}
}

func TestObjectFlight_PanicRecovery(t *testing.T) {
	g := &ObjectFlightGroup{}
	_, _, err := g.Do("key", 0, func() (*http.Response, error) {
		panic("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "panic") {
		t.Fatalf("expected panic error, got %v", err)
	}
}
