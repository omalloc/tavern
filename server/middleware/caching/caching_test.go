package caching

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/omalloc/tavern/internal/protocol"
)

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
