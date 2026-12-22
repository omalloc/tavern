package caching

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/omalloc/tavern/proxy"
)

type fileChangeProxy struct {
	proxy.Proxy
	resp *http.Response
}

func (p fileChangeProxy) Do(*http.Request, bool, time.Duration) (*http.Response, error) {
	return p.resp, nil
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
