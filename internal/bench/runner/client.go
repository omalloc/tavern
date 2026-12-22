package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/omalloc/tavern/internal/bench"
	"github.com/omalloc/tavern/internal/bench/origin"
	"github.com/omalloc/tavern/internal/bench/report"
	"github.com/omalloc/tavern/internal/protocol"
	"github.com/omalloc/tavern/pkg/x/http/rangecontrol"
)

type client struct {
	target, control *http.Client
	cfg             *bench.Config
	rangeSpec       rangecontrol.ByteRange
	probe           []string // non-nil only during the no-refill probe
	fillTTLs        []int    // X-CacheTime observed on the first pass
}

func noRedirect(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }

func newClient(cfg *bench.Config) *client {
	addr := cfg.Target.Dial
	network := "tcp"
	if strings.HasPrefix(addr, "/") {
		network = "unix"
	}
	dialer := new(net.Dialer)
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		MaxIdleConnsPerHost: cfg.Load.MaxInflight, MaxIdleConns: cfg.Load.MaxInflight,
		MaxConnsPerHost: cfg.Load.MaxInflight, IdleConnTimeout: 90 * time.Second, DisableCompression: true,
	}
	c := &client{
		cfg:     cfg,
		target:  &http.Client{Transport: tr, Timeout: cfg.Target.Timeout, CheckRedirect: noRedirect},
		control: &http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 5 * time.Second, CheckRedirect: noRedirect},
	}
	if cfg.Workload.Range != "" {
		ranges, _ := rangecontrol.Parse(cfg.Workload.Range, uint64(cfg.Workload.Size))
		c.rangeSpec = ranges[0]
	}
	return c
}

type verifier struct {
	object   origin.Content
	offset   int64
	mismatch bool
	buf      [4096]byte
}

var _ io.Writer = (*verifier)(nil)

func (v *verifier) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !v.mismatch {
		b := v.buf[:min(len(p), len(v.buf))]
		_, _ = v.object.ReadAt(b, v.offset)
		v.mismatch = !bytes.Equal(b, p[:len(b)])
		v.offset += int64(len(b))
		p = p[len(b):]
	}
	return n, nil
}

func failure(err error) string {
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return "timeout"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "short_read"
	}
	return "network"
}

func (c *client) get(ctx context.Context, path string, partial, verify bool, planned time.Time) (s report.Sample) {
	start := time.Now()
	if !planned.IsZero() {
		s.Delay = max(0, start.Sub(planned))
	}
	s.Status = report.Unknown
	var connection, ttfb atomic.Int64
	defer func() {
		s.Finished = time.Now()
		s.Elapsed = s.Finished.Sub(start)
		s.Connection = time.Duration(connection.Load())
		s.TTFB = time.Duration(ttfb.Load())
	}()
	trace := &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { connection.Store(int64(time.Since(start))) },
		GotFirstResponseByte: func() { ttfb.Store(int64(time.Since(start))) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, "http://"+c.cfg.Target.Host+path, nil)
	if err != nil {
		s.Failure = "request"
		return
	}
	req.Header.Set("Accept-Encoding", "identity")
	if c.probe != nil {
		req.Header.Set(origin.ProbeHeader, "1")
	}
	size := c.cfg.Workload.Size
	wantCode, wantSize, offset := http.StatusOK, size, int64(0)
	if partial {
		req.Header.Set("Range", c.cfg.Workload.Range)
		wantCode, wantSize, offset = http.StatusPartialContent, c.rangeSpec.Length(), c.rangeSpec.Start
	}
	resp, err := c.target.Do(req)
	if err != nil {
		s.Failure = failure(err)
		return
	}
	s.HTTP = resp.StatusCode
	s.Status = report.Status(resp.Header.Get(protocol.ProtocolCacheStatusKey))
	if c.fillTTLs != nil {
		s.CacheSeconds, _ = strconv.Atoi(resp.Header.Get(protocol.ProtocolCacheTime))
	}
	var check *verifier
	dst := io.Discard
	if verify && s.HTTP == wantCode {
		s.Checked = true
		check = &verifier{object: origin.Object(path, c.cfg.Origin.Version), offset: offset}
		dst = check
	}
	s.Bytes, err = io.Copy(dst, resp.Body)
	closeErr := resp.Body.Close()
	switch {
	case err != nil:
		s.Failure = failure(err)
	case closeErr != nil:
		s.Failure = failure(closeErr)
	case s.HTTP != wantCode:
		s.Failure = "http_status"
	case partial && resp.Header.Get("Content-Range") != c.rangeSpec.ContentRange(uint64(size)):
		s.Failure = "content_range"
	case s.Bytes != wantSize:
		s.Failure = "length"
	case check != nil && check.mismatch:
		s.Failure = "content"
	}
	return
}

func fetch(ctx context.Context, client *http.Client, url string, read func(io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return read(resp.Body)
}
