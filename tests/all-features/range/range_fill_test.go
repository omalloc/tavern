package range_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/pkg/e2e"
)

func TestRangeFillMultipleGapsMD5(t *testing.T) {
	const chunkSize = 1 << 19              // slice_size in tests/config.test.yaml
	f := e2e.GenFile(t, 6*chunkSize+12345) // Six full chunks and a short tail.
	url := "http://cache.example.com/cases/range/fill/" + f.MD5
	defer e2e.Purge(t, url)

	var mu sync.Mutex
	var originRanges []string
	source := e2e.New(url, e2e.RespCallbackFile(f, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=600")
		mu.Lock()
		originRanges = append(originRanges, r.Header.Get("Range"))
		mu.Unlock()
	}))
	defer source.Close()

	checkOrigin := func(want ...string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		require.ElementsMatch(t, want, originRanges)
		originRanges = nil
	}
	chunkRange := func(i int) string {
		return fmt.Sprintf("bytes=%d-%d", i*chunkSize, (i+1)*chunkSize-1)
	}
	get := func(rawRange string, status int, cache string, size int, md5 string) {
		t.Helper()
		resp, err := source.Do(func(r *http.Request) {
			if rawRange != "" {
				r.Header.Set("Range", rawRange)
			}
		})
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, status, resp.StatusCode)
		gotCache, _, _ := strings.Cut(resp.Header.Get(protocol.ProtocolCacheStatusKey), " ")
		require.Equal(t, cache, gotCache)
		require.Equal(t, int64(size), resp.ContentLength)

		body, err := io.ReadAll(resp.Body)
		assert.NoError(t, err)
		assert.Equal(t, size, len(body))
		require.Equal(t, md5, e2e.SumMD5(body), "%s response body MD5", cache)
	}

	for _, i := range []int{1, 3, 5} {
		cache := "PART_MISS"
		if i == 1 {
			cache = "MISS"
		}
		get(chunkRange(i), http.StatusPartialContent, cache, chunkSize, e2e.HashFile(f.Path, i*chunkSize, chunkSize))
	}
	checkOrigin(chunkRange(1), chunkRange(3), chunkRange(5))

	// The full GET must continue past the first upstream + cached chunk pair.
	get("", http.StatusOK, "PART_HIT", f.Size, f.MD5)
	checkOrigin(chunkRange(0), chunkRange(2), chunkRange(4), chunkRange(6))

	get("", http.StatusOK, "HIT", f.Size, f.MD5)
	checkOrigin()
}
