package caching

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	configv1 "github.com/omalloc/tavern/api/defined/v1/middleware"
	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/conf"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/proxy"
	"github.com/omalloc/tavern/storage"
	"github.com/stretchr/testify/require"
)

func TestWritebackHTTP(t *testing.T) {
	defer storage.SetDefault(storage.Current())
	defer proxy.SetDefault(proxy.GetProxy())
	s, err := storage.New(&conf.Storage{Driver: "native", DBType: "pebble", DBPath: ".indexdb",
		Migration: &conf.Migration{Enabled: true, Mode: "writeback",
			Admission: conf.Admission{MinHits: 2, Window: time.Minute},
			Promote:   conf.Promote{MinHits: 3, Window: time.Minute, MaxConcurrency: 1},
			WriteBack: conf.WriteBack{MaxConcurrency: 1, MaxBytesPerSecond: 65536, PerDiskBytesPerSecond: 65536, PerDiskQueueBytes: 65536, PerDiskQueueItems: 4}},
		Buckets: []*conf.Bucket{{Path: t.TempDir(), Type: "hot"}, {Path: t.TempDir(), Type: "warm"}}}, log.DefaultLogger)
	require.NoError(t, err)
	defer s.Close()
	storage.SetDefault(s)
	upstream := &http.Response{}
	proxy.SetDefault(fileChangeProxy{resp: upstream})
	mw, cleanup, err := Middleware(&configv1.Middleware{Options: map[string]any{"slice_size": 4, "collapsed_request": false}})
	require.NoError(t, err)
	defer cleanup()
	rt := mw(nil)
	request := func(url, status string, purge bool) {
		*upstream = http.Response{StatusCode: 200, ContentLength: 10, Header: http.Header{"Content-Length": {"10"}, "Cache-Control": {"max-age=7200"}}, Body: io.NopCloser(strings.NewReader("helloworld"))}
		resp, err := rt.RoundTrip(httptest.NewRequest("GET", url, nil))
		require.NoError(t, err)
		require.Equal(t, status, strings.Fields(resp.Header.Get(protocol.ProtocolCacheStatusKey))[0])
		if purge {
			require.ErrorIs(t, s.PURGE(url, v1.PurgeControl{Hard: true}), v1.ErrKeyNotFound)
		}
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, "helloworld", string(data))
	}
	const url = "http://example.org/a"
	request(url, "MISS", true)
	request(url, "MISS", false)
	request(url, "HIT", false)
	require.NoError(t, s.PURGE(url, v1.PurgeControl{Hard: true}))
	request(url, "MISS", false)

	const video = "http://example.org/video"
	get := func(rng, contentRange, etag, data, want string) {
		t.Helper()
		header := http.Header{"Cache-Control": {"max-age=7200"}}
		header.Set("Content-Length", strconv.Itoa(len(data)))
		status := http.StatusOK
		if contentRange != "" {
			header.Set("Content-Range", contentRange)
			status = http.StatusPartialContent
		}
		if etag != "" {
			header.Set("ETag", etag)
		}
		*upstream = http.Response{StatusCode: status, ContentLength: int64(len(data)), Header: header, Body: io.NopCloser(strings.NewReader(data))}
		req := httptest.NewRequest("GET", video, nil)
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, want, string(body))
	}
	get("bytes=0-3", "bytes 0-3/8", `"v1"`, "abcd", "abcd")
	get("bytes=4-7", "bytes 4-7/8", `"v1"`, "efgh", "efgh")
	get("", "", "", "unused", "abcdefgh")
	require.NoError(t, s.PURGE(video, v1.PurgeControl{Hard: true}))
	get("bytes=0-3", "bytes 0-3/8", `"v1"`, "abcd", "abcd")
	get("bytes=4-7", "bytes 4-7/8", "", "EFGH", "EFGH")
	get("", "", "", "ABCDEFGH", "ABCDEFGH")

	const vary = "http://example.org/lang"
	representation := func(lang, data, want string, code int) {
		t.Helper()
		header := http.Header{"Cache-Control": {"max-age=7200"}, "Vary": {"Accept-Language"}, "Etag": {`"v1"`}}
		header.Set("Content-Length", strconv.Itoa(len(data)))
		*upstream = http.Response{StatusCode: code, ContentLength: int64(len(data)), Header: header, Body: io.NopCloser(strings.NewReader(data))}
		req := httptest.NewRequest("GET", vary, nil)
		req.Header.Set("Accept-Language", lang)
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, want, string(body))
	}
	representation("en", "hello", "hello", 200)
	representation("fr", "salut", "salut", 200)
	representation("en", "unused", "hello", 200)
	require.NoError(t, s.PURGE(vary, v1.PurgeControl{MarkExpired: true}))
	representation("fr", "", "salut", 304)
	representation("fr", "unused", "salut", 200)
	representation("en", "world", "world", 200)
	representation("en", "unused", "world", 200)
}

func TestCompletedAccess(t *testing.T) {
	for _, size := range []int64{3, 5, -1} {
		n := 0
		b := &observedBody{ReadCloser: io.NopCloser(strings.NewReader("abc")), length: size, done: func() { n++ }}
		_, err := io.Copy(io.Discard, b)
		require.NoError(t, err)
		require.NoError(t, b.Close())
		require.NoError(t, b.Close())
		require.Equal(t, size != 5, n == 1)
	}
}
