package origin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/internal/bench"
)

func TestRangeConditionalAndStats(t *testing.T) {
	c := &bench.Config{Origin: bench.Origin{MaxAge: 90, Version: 1}, Workload: bench.Workload{Size: 1024}}
	s := New(c)
	get := func(path, key, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if key != "" {
			req.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w
	}
	snapshot := func() Snapshot {
		var snap Snapshot
		require.NoError(t, json.Unmarshal(get(StatsPath, "", "").Body.Bytes(), &snap))
		return snap
	}
	before := snapshot()
	const path = "/bench/test/hot/3"
	full := get(path, "", "")
	require.Equal(t, 200, full.Code)
	require.Len(t, full.Body.Bytes(), 1024)
	require.NotEmpty(t, full.Header().Get("Last-Modified"))
	require.Equal(t, "public, max-age=90", full.Header().Get("Cache-Control"))
	r := get(path, "Range", "bytes=7-846")
	require.Equal(t, 206, r.Code)
	require.Equal(t, "bytes 7-846/1024", r.Header().Get("Content-Range"))
	require.Equal(t, full.Body.Bytes()[7:847], r.Body.Bytes())
	require.Equal(t, 304, get(path, "If-None-Match", full.Header().Get("ETag")).Code)
	require.Equal(t, 404, get("/other", "", "").Code)
	d, err := snapshot().Since(before)
	require.NoError(t, err)
	require.Equal(t, Counters{Requests: 3, Bytes: 1024 + 840, Status: map[int]int64{200: 1, 206: 1, 304: 1}}, d)
	require.NotEqual(t, full.Body.Bytes(), get(path+"1", "", "").Body.Bytes())
	require.NotEqual(t, Object(path, 1), Object(path, 2))
}
