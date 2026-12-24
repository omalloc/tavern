package multirange

import (
	"bytes"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	configv1 "github.com/omalloc/tavern/api/defined/v1/middleware"
	xhttp "github.com/omalloc/tavern/pkg/x/http"
	"github.com/omalloc/tavern/server/middleware"
)

type recordingRoundTripper struct {
	calls       int
	rangeHeader string
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	r.rangeHeader = req.Header.Get("Range")
	return &http.Response{
		StatusCode: http.StatusNoContent,
		Header:     make(http.Header),
		Body:       io.NopCloser(http.NoBody),
	}, nil
}

func newTestRoundTripper(t *testing.T, origin http.RoundTripper) http.RoundTripper {
	t.Helper()

	mw, cleanup, err := Middleware(&configv1.Middleware{})
	if err != nil {
		t.Fatalf("Middleware() error = %v", err)
	}
	t.Cleanup(cleanup)

	return mw(origin)
}

func TestMiddlewarePassesSingleSuffixRangeThrough(t *testing.T) {
	tests := []string{
		"bytes=-512",
		"bytes= -512",
	}

	for _, rawRange := range tests {
		t.Run(rawRange, func(t *testing.T) {
			origin := &recordingRoundTripper{}
			rt := newTestRoundTripper(t, origin)

			req, err := http.NewRequest(http.MethodGet, "http://example.com/file", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", rawRange)

			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("RoundTrip() error = %v", err)
			}
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			if origin.calls != 1 {
				t.Fatalf("origin calls = %d, want 1", origin.calls)
			}
			if origin.rangeHeader != rawRange {
				t.Fatalf("origin Range = %q, want %q", origin.rangeHeader, rawRange)
			}
		})
	}
}

func TestMiddlewarePassesSingleRangeThrough(t *testing.T) {
	origin := &recordingRoundTripper{}
	rt := newTestRoundTripper(t, origin)

	req, err := http.NewRequest(http.MethodGet, "http://example.com/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-499")

	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip() error = %v", err)
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	if origin.calls != 1 {
		t.Fatalf("origin calls = %d, want 1", origin.calls)
	}
}

func TestMiddlewareRejectsInvalidRange(t *testing.T) {
	tests := []string{
		"bytes=abc",
		"bytes=-abc",
		"bytes=-",
	}

	for _, rawRange := range tests {
		t.Run(rawRange, func(t *testing.T) {
			origin := &recordingRoundTripper{}
			rt := newTestRoundTripper(t, origin)

			req, err := http.NewRequest(http.MethodGet, "http://example.com/file", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Range", rawRange)

			resp, err := rt.RoundTrip(req)
			if err == nil {
				t.Fatal("RoundTrip() error = nil, want error")
			}
			if resp != nil {
				t.Fatalf("RoundTrip() response = %#v, want nil", resp)
			}
			if origin.calls != 0 {
				t.Fatalf("origin calls = %d, want 0", origin.calls)
			}
			bizErr, ok := xhttp.ParseBizError(err)
			if !ok {
				t.Fatalf("error type = %T, want xhttp.BizError", err)
			}
			if bizErr.Code() != http.StatusRequestedRangeNotSatisfiable {
				t.Fatalf("error code = %d, want %d", bizErr.Code(), http.StatusRequestedRangeNotSatisfiable)
			}
		})
	}
}

func TestMiddlewareDoesNotPassMixedSuffixMultiRangeThrough(t *testing.T) {
	origin := &recordingRoundTripper{}
	rt := newTestRoundTripper(t, origin)

	req, err := http.NewRequest(http.MethodGet, "http://example.com/file", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-99,-512")

	resp, err := rt.RoundTrip(req)
	if err == nil {
		t.Fatal("RoundTrip() error = nil, want error")
	}
	if resp != nil {
		t.Fatalf("RoundTrip() response = %#v, want nil", resp)
	}
	if origin.calls != 1 {
		t.Fatalf("origin calls = %d, want 1 (HEAD request)", origin.calls)
	}
	bizErr, ok := xhttp.ParseBizError(err)
	if !ok {
		t.Fatalf("error type = %T, want xhttp.BizError", err)
	}
	if bizErr.Code() != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("error code = %d, want %d", bizErr.Code(), http.StatusRequestedRangeNotSatisfiable)
	}
}

func TestMultiRangeResponses(t *testing.T) {
	const data = "0123456789abcdef"
	for _, tc := range []struct {
		name   string
		raw    string
		merge  bool
		ranges []string
		bodies []string
	}{
		{"adjacent", "0-2,3-5", false, []string{"0-2", "3-5"}, []string{"012", "345"}},
		{"overlap", "0-4,3-6", false, []string{"0-4", "3-6"}, []string{"01234", "3456"}},
		{"merge adjacent", "3-5,0-2", true, []string{"0-5"}, []string{"012345"}},
		{"merge overlap", "0-4,3-6", true, []string{"0-6"}, []string{"0123456"}},
		{"merge some", "0-2,2-4,14-99", true, []string{"0-4", "14-15"}, []string{"01234", "ef"}},
		{"clipped end", "0-0,13-100", false, []string{"0-0", "13-15"}, []string{"0", "def"}},
		{"preserve order", "-2,1-1,9-", false, []string{"14-15", "1-1", "9-15"}, []string{"ef", "1", "9abcdef"}},
		{"oversized suffix", "8-9,-4294967296", false, []string{"8-9", "0-15"}, []string{"89", data}},
		{"duplicate", "1-2,1-2", false, []string{"1-2", "1-2"}, []string{"12", "12"}},
		{"one satisfiable", "16-,9-99,42-53", false, []string{"9-15"}, []string{"9abcdef"}},
		{"none satisfiable", "16-,20-30,-0", false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mw, cleanup, err := Middleware(&configv1.Middleware{Options: map[string]any{"merge": tc.merge}})
			require.NoError(t, err)
			t.Cleanup(cleanup)
			rt := mw(middleware.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/octet-stream")
				http.ServeContent(w, req, "data.bin", time.Time{}, strings.NewReader(data))
				return w.Result(), nil
			}))
			req := httptest.NewRequest(http.MethodGet, "http://example.com/file", nil)
			req.Header.Set("Range", "bytes="+tc.raw)
			resp, err := rt.RoundTrip(req)
			require.Equal(t, "bytes="+tc.raw, req.Header.Get("Range"))
			if len(tc.ranges) == 0 {
				biz, ok := xhttp.ParseBizError(err)
				require.True(t, ok)
				require.Equal(t, http.StatusRequestedRangeNotSatisfiable, biz.Code())
				require.Equal(t, "bytes */16", biz.Headers().Get("Content-Range"))
				return
			}
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusPartialContent, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.EqualValues(t, len(body), resp.ContentLength)
			require.Equal(t, strconv.Itoa(len(body)), resp.Header.Get("Content-Length"))
			if len(tc.ranges) == 1 {
				require.Equal(t, "bytes "+tc.ranges[0]+"/16", resp.Header.Get("Content-Range"))
				require.Equal(t, "application/octet-stream", resp.Header.Get("Content-Type"))
				require.Equal(t, tc.bodies[0], string(body))
				return
			}
			require.Empty(t, resp.Header.Get("Content-Range"))
			media, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			require.NoError(t, err)
			require.Equal(t, "multipart/byteranges", media)
			reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			for i, want := range tc.bodies {
				part, err := reader.NextPart()
				require.NoError(t, err)
				require.Equal(t, "bytes "+tc.ranges[i]+"/16", part.Header.Get("Content-Range"))
				require.Equal(t, "application/octet-stream", part.Header.Get("Content-Type"))
				got, err := io.ReadAll(part)
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
			_, err = reader.NextPart()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestMultiRangeRejectsUnknownOrOverflowingSize(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		length       int64
		contentRange string
		wantRange    string
	}{
		{"unknown length", http.StatusOK, -1, "", ""},
		{"unknown total", http.StatusPartialContent, 1, "bytes 0-0/*", ""},
		{"missing total", http.StatusPartialContent, 1, "", ""},
		{"length overflow", http.StatusOK, math.MaxInt64, "", "bytes */9223372036854775807"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := newTestRoundTripper(t, middleware.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodHead, req.Method)
				return &http.Response{
					StatusCode:    tc.status,
					ContentLength: tc.length,
					Header:        http.Header{"Content-Range": {tc.contentRange}},
					Body:          http.NoBody,
				}, nil
			}))
			req := httptest.NewRequest(http.MethodGet, "http://example.com/file", nil)
			req.Header.Set("Range", "bytes=0-,1-")
			resp, err := rt.RoundTrip(req)
			require.Nil(t, resp)
			biz, ok := xhttp.ParseBizError(err)
			require.True(t, ok)
			require.Equal(t, http.StatusRequestedRangeNotSatisfiable, biz.Code())
			require.Equal(t, tc.wantRange, biz.Headers().Get("Content-Range"))
		})
	}
}
