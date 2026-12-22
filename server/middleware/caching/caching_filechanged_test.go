package caching

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/proxy"
)

type fileChangeProxy struct {
	proxy.Proxy
	resp *http.Response
}

func (p fileChangeProxy) Do(*http.Request, bool, time.Duration) (*http.Response, error) {
	return p.resp, nil
}

func TestFileChangeSize(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		code                 int
		length, contentRange string
		changed              bool
	}{
		{"larger", 200, "20", "", true},
		{"full response ignores range", 200, "16", "bytes 4-7/20", false},
		{"empty", 200, "0", "", true},
		{"shorter", 206, "4", "bytes 4-7/12", true},
		{"unchanged total", 206, "4", "bytes 4-7/16", false},
		{"missing range", 206, "4", "", false},
		{"unknown length", 200, "", "", false},
		{"not modified", 304, "0", "", false},
		{"upstream error", 502, "0", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "http://example.com/file", nil)
			req.Header.Set(protocol.ProtocolCheckETag, protocol.FlagOff)
			req.Header.Set(protocol.ProtocolCheckLm, protocol.FlagOff)
			c := newVaryTestCaching(t, req)
			c.md.Size = 16
			c.md.Chunks.Set(0)
			h := http.Header{"Cache-Control": {"no-store"}}
			if tc.length != "" {
				h.Set("Content-Length", tc.length)
			}
			if tc.contentRange != "" {
				h.Set("Content-Range", tc.contentRange)
			}
			c.proxyClient = fileChangeProxy{resp: &http.Response{StatusCode: tc.code, Header: h, Body: http.NoBody}}
			c.processor = NewProcessorChain(NewFileChangedProcessor())
			resp, err := c.doProxy(req, tc.code == 206)
			if tc.code == 502 || (tc.code == 206 && tc.contentRange == "") {
				require.Error(t, err)
				require.EqualValues(t, 16, c.md.Size)
			} else {
				require.NoError(t, err)
			}
			closeBody(resp)
			require.Equal(t, tc.changed, c.fileChanged)
			require.Equal(t, !tc.changed, c.md.Chunks.Contains(0))
		})
	}
}

func TestFileChangeWithoutLength(t *testing.T) {
	for _, key := range []string{"ETag", "Last-Modified"} {
		for _, flag := range []string{protocol.FlagOff, protocol.FlagOn} {
			t.Run(key+"/"+flag, func(t *testing.T) {
				req := httptest.NewRequest("GET", "http://example.com/file", nil)
				req.Header.Set(protocol.ProtocolCheckETag, protocol.FlagOff)
				req.Header.Set(protocol.ProtocolCheckLm, protocol.FlagOff)
				c := newVaryTestCaching(t, req)
				h := http.Header{"Cache-Control": {"no-store"}}
				if key == "ETag" {
					req.Header.Set(protocol.ProtocolCheckETag, flag)
					c.md.Headers.Set(key, `"old"`)
					h.Set(key, `"new"`)
				} else {
					req.Header.Set(protocol.ProtocolCheckLm, flag)
					c.md.Headers.Set(key, "Sun, 06 Nov 1994 08:49:37 GMT")
					h.Set(key, "Sun, 06 Nov 1994 08:49:38 GMT")
				}
				c.proxyClient = fileChangeProxy{resp: &http.Response{StatusCode: 200, Header: h, Body: http.NoBody, ContentLength: -1}}
				c.processor = NewProcessorChain(NewFileChangedProcessor())
				resp, err := c.doProxy(req, false)
				require.NoError(t, err)
				defer resp.Body.Close()
				require.Equal(t, flag == protocol.FlagOn, c.fileChanged)
			})
		}
	}
}

func TestFileChangeUnknownRangeTotal(t *testing.T) {
	req := newFillRangeRequest(t, "bytes=5-6")
	c := newVaryTestCaching(t, req)
	c.md.Size = 16
	c.processor = NewProcessorChain(NewFileChangedProcessor(), NewFillRangeProcessor(WithChunkSize(4)))
	c.proxyClient = fileChangeProxy{resp: &http.Response{
		StatusCode: http.StatusPartialContent,
		Header:     http.Header{"Content-Range": {"bytes 4-7/*"}, "Content-Length": {"4"}},
		Body:       io.NopCloser(strings.NewReader("4567")),
	}}
	resp, err := c.doProxy(req, true)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.False(t, c.fileChanged)
	require.False(t, c.cacheable)
	require.EqualValues(t, 16, c.md.Size)
	require.Equal(t, "bytes 5-6/*", resp.Header.Get("Content-Range"))
	require.Equal(t, "2", resp.Header.Get("Content-Length"))
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "56", string(body))
}
