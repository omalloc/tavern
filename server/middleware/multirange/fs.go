package multirange

import (
	"math"
	"mime/multipart"

	"github.com/omalloc/tavern/pkg/x/http/rangecontrol"
)

type countingWriter int64

func (w *countingWriter) Write(p []byte) (n int, err error) {
	*w += countingWriter(len(p))
	return len(p), nil
}

// Count the actual MIME framing without buffering any response payload.
func rangesMIMESize(ranges []rangecontrol.ByteRange, contentType string, contentSize int64, boundary string) (int64, error) {
	var w countingWriter
	mw := multipart.NewWriter(&w)
	if err := mw.SetBoundary(boundary); err != nil {
		return 0, err
	}
	for _, ra := range ranges {
		if _, err := mw.CreatePart(ra.MimeHeader(contentType, uint64(contentSize))); err != nil {
			return 0, err
		}
	}
	if err := mw.Close(); err != nil {
		return 0, err
	}
	size := int64(w)
	for _, ra := range ranges {
		if ra.Length() > math.MaxInt64-size {
			return 0, rangeError(contentSize, "multipart content length overflow")
		}
		size += ra.Length()
	}
	return size, nil
}
