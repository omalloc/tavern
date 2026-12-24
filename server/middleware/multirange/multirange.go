package multirange

import (
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"strconv"

	configv1 "github.com/omalloc/tavern/api/defined/v1/middleware"
	"github.com/omalloc/tavern/pkg/traces"
	xhttp "github.com/omalloc/tavern/pkg/x/http"
	"github.com/omalloc/tavern/pkg/x/http/rangecontrol"
	"github.com/omalloc/tavern/server/middleware"
)

type middlewareOption struct {
	Merge bool `json:"merge" yaml:"merge"`
}

func init() {
	middleware.Register("multirange", Middleware)
}

func Middleware(c *configv1.Middleware) (middleware.Middleware, func(), error) {
	var opts middlewareOption
	if err := c.Unmarshal(&opts); err != nil {
		return nil, nil, err
	}

	return func(origin http.RoundTripper) http.RoundTripper {
		return middleware.RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			raw := req.Header.Get("Range")
			if raw == "" {
				return origin.RoundTrip(req)
			}

			// Validate syntax without dropping large suffixes before we know the size.
			specs, err := rangecontrol.Parse(raw, math.MaxInt64)
			if err != nil {
				return nil, rangeError(-1, err.Error())
			}
			if len(specs) <= 1 {
				return origin.RoundTrip(req)
			}

			head, err := prefetchResource(req, origin)
			if err != nil {
				return nil, err
			}
			if head.Body != nil {
				_ = head.Body.Close()
			}

			size := head.ContentLength
			if value := head.Header.Get("Content-Range"); value != "" || head.StatusCode == http.StatusPartialContent {
				// The probe's Content-Length may describe only byte 0.
				cr, err := rangecontrol.ParseContentRange(value)
				if err != nil {
					return nil, rangeError(-1, err.Error())
				}
				size = cr.Size
			}
			if size <= 0 {
				return nil, rangeError(size, "unable to resolve range without object size")
			}

			ranges, err := rangecontrol.ParseRange(raw, size)
			if err != nil {
				return nil, rangeError(size, err.Error())
			}
			if opts.Merge {
				ranges = rangecontrol.MergeRanges(ranges)
			}
			if len(ranges) == 1 {
				// The caching layer reads only the first range in a request.
				single := req.Clone(req.Context())
				single.Header.Set("Range", ranges[0].String())
				return origin.RoundTrip(single)
			}
			return multipartResponse(req, origin, head.Header, ranges, size)
		})
	}, middleware.EmptyCleanup, nil
}

func rangeError(size int64, msg string) error {
	h := make(http.Header)
	h.Set("X-Error", msg)
	if size >= 0 {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
	}
	return xhttp.NewBizError(http.StatusRequestedRangeNotSatisfiable, h)
}

func multipartResponse(req *http.Request, origin http.RoundTripper, head http.Header, ranges []rangecontrol.ByteRange, size int64) (*http.Response, error) {
	ctype := head.Get("Content-Type")
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	length, err := rangesMIMESize(ranges, ctype, size, mw.Boundary())
	if err != nil {
		return nil, err
	}

	header := make(http.Header)
	xhttp.CopyHeadersWithout(header, head, "Content-Length", "Content-Range", "Content-Type")
	header.Set("Accept-Ranges", "bytes")
	header.Set("Content-Length", strconv.FormatInt(length, 10))
	header.Set("Content-Type", "multipart/byteranges; boundary="+mw.Boundary())
	resp := &http.Response{
		StatusCode:    http.StatusPartialContent,
		Header:        header,
		ContentLength: length,
		Body:          http.NoBody,
	}
	if req.Method == http.MethodHead {
		return resp, nil
	}

	resp.Body = pr
	// Snapshot the trace before the caller starts recording the response.
	trace := traces.FromContext(req.Context()).Clone()
	go func() {
		for _, ra := range ranges {
			part, err := mw.CreatePart(ra.MimeHeader(ctype, uint64(size)))
			if err == nil {
				err = writeRange(part, req, origin, ra, trace)
			}
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		_ = pw.CloseWithError(mw.Close())
	}()
	return resp, nil
}

func writeRange(dst io.Writer, req *http.Request, origin http.RoundTripper, ra rangecontrol.ByteRange, trace *traces.Trace) error {
	tr := trace.Clone()
	tr.RequestID = fmt.Sprintf("%s@%d-%d", tr.RequestID, ra.Start, ra.End)
	sub := req.Clone(traces.NewContext(req.Context(), tr))
	sub.Header.Set("Range", ra.String())
	resp, err := origin.RoundTrip(sub)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("unexpected status %d for %s", resp.StatusCode, ra.String())
	}
	n, err := io.Copy(dst, resp.Body)
	if err != nil {
		return err
	}
	if n != ra.Length() {
		return fmt.Errorf("received %d bytes for %s, expected %d", n, ra.String(), ra.Length())
	}
	return nil
}

// 发起 HEAD 请求获取资源信息; content-type, content-length
func prefetchResource(req *http.Request, next http.RoundTripper) (*http.Response, error) {
	newreq := req.Clone(req.Context())
	newreq.Header.Set("Range", "bytes=0-0")
	newreq.Method = http.MethodHead
	head, err1 := next.RoundTrip(newreq)
	if err1 != nil {
		return backoff(req, next)
	}

	return head, err1
}

func backoff(oldReq *http.Request, next http.RoundTripper) (*http.Response, error) {
	nreq := oldReq.Clone(oldReq.Context())
	nreq.Method = http.MethodGet
	nreq.Header.Set("Range", "bytes=0-0") // 取一个字节
	return next.RoundTrip(nreq)
}
