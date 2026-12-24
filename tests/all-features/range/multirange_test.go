package range_test

import (
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/pkg/e2e"
)

func TestMultiRangeMD5(t *testing.T) {
	const size = 4*512*1024 + 300*1024
	f := e2e.GenFile(t, size)
	url := "http://cache.example.com/cases/range/multi/" + f.MD5
	defer e2e.Purge(t, url)

	var calls atomic.Int32
	source := e2e.New(url, e2e.RespCallbackFile(f, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Cache-Control", "max-age=600")
		w.Header().Set("Content-Type", "application/octet-stream")
	}))
	defer source.Close()

	type span struct{ start, end int }
	check := func(t *testing.T, raw string, want ...span) {
		t.Helper()
		resp, err := source.Do(func(r *http.Request) {
			r.Header.Set("Range", "bytes="+raw)
		})
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusPartialContent, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, strconv.Itoa(len(body)), resp.Header.Get("Content-Length"))
		require.Empty(t, resp.Header.Get("Content-Range"))
		media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		require.NoError(t, err)
		require.Equal(t, "multipart/byteranges", media)
		require.NotEmpty(t, params["boundary"])

		reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for _, s := range want {
			part, err := reader.NextPart()
			require.NoError(t, err)
			require.Equal(t, fmt.Sprintf("bytes %d-%d/%d", s.start, s.end, size), part.Header.Get("Content-Range"))
			require.Equal(t, "application/octet-stream", part.Header.Get("Content-Type"))
			data, err := io.ReadAll(part)
			require.NoError(t, err)
			length := s.end - s.start + 1
			require.Len(t, data, length)
			require.Equal(t, e2e.HashFile(f.Path, s.start, length), e2e.SumMD5(data))
		}
		_, err = reader.NextPart()
		require.ErrorIs(t, err, io.EOF)
	}

	// tests/config.test.yaml uses merge: false. Preserve each requested part,
	// including repeated bytes, on a miss, a partial hit and a full hit.
	t.Run("adjacent", func(t *testing.T) {
		check(t, "0-100,101-150", span{0, 100}, span{101, 150})
	})
	t.Run("overlapping", func(t *testing.T) {
		check(t, "0-100,80-150", span{0, 100}, span{80, 150})
	})
	t.Run("clipped tail", func(t *testing.T) {
		check(t, "0-31,2404192-2404481", span{0, 31}, span{size - 160, size - 1})
	})

	resp, err := source.Do(func(*http.Request) {})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, f.MD5, e2e.HashBody(resp))

	before := calls.Load()
	t.Run("cached suffix and cross-chunk range", func(t *testing.T) {
		check(t, "-32,524281-524300", span{size - 32, size - 1}, span{524281, 524300})
	})
	require.Equal(t, before, calls.Load(), "cached Multi-Range went back to origin")
}
