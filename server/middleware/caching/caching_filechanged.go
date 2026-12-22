package caching

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/internal/protocol"
)

// _ is a compile-time assertion to ensure FileChangedProcessor implements the Processor interface.
var _ Processor = (*FileChangedProcessor)(nil)

// FileChangeOption represents a functional option for configuring a FileChangedProcessor.
type FileChangeOption func(r *FileChangedProcessor)

// FileChangedProcessor handles the detection and processing of file changes during cache operations.
type FileChangedProcessor struct {
}

// Lookup determines the validity of a file change based on the provided caching mechanism and HTTP request.
func (r *FileChangedProcessor) Lookup(_ *Caching, _ *http.Request) (bool, error) {
	return true, nil
}

// PreRequest processes the HTTP request before it is sent, potentially modifying it, and returns the updated request.
func (r *FileChangedProcessor) PreRequest(_ *Caching, req *http.Request) (*http.Request, error) {
	return req, nil
}

// Compare before doProxy replaces the cached size with the upstream total.
func (c *Caching) checkContentLength(size uint64) {
	obj := c.md
	if obj == nil || c.revalidate || obj.IsVary() || obj.Size == size {
		return
	}
	c.log.Warnf("FileChangedProcessor: cl not match, old: %d, new: %d, id: %s", obj.Size, size, c.id.String())
	c.discardChangedFile("file changed with cl not match")
}

func (c *Caching) discardChangedFile(reason string) {
	c.fileChanged = true
	c.md.Chunks.Clear()
	_ = c.bucket.DiscardWithMessage(c.req.Context(), c.id, reason)
}

// PostRequest checks validators independently of whether the total size is known.
func (r *FileChangedProcessor) PostRequest(c *Caching, _ *http.Request, resp *http.Response) (*http.Response, error) {
	obj := c.md
	if c.fileChanged || obj == nil || obj.IsVary() ||
		(resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent) {
		return resp, nil
	}
	// RevalidateProcessor resets c.revalidate before passing its result down the chain.
	if c.revalidate || c.cacheStatus == storage.CacheRevalidateHit || c.cacheStatus == storage.CacheRevalidateMiss {
		return resp, nil
	}

	if protocol.CheckEtag(c.req.Header) {
		oldEtag := obj.Headers.Get("ETag")
		newEtag := resp.Header.Get("ETag")
		if oldEtag != "" && newEtag != "" && !strings.EqualFold(oldEtag, newEtag) {
			c.log.Warnf("FileChangedProcessor: etag not match, old: %q, new: %q, id: %s", oldEtag, newEtag, c.id.String())
			c.discardChangedFile("file changed with etag not match")
			return resp, nil
		}
	}

	if protocol.CheckLm(c.req.Header) {
		objLastModified := obj.Headers.Get("Last-Modified")
		respLastModified := resp.Header.Get("Last-Modified")
		if objLastModified != "" && respLastModified != "" {
			oldLm, err1 := parseLastModified(objLastModified)
			newLm, err2 := parseLastModified(respLastModified)
			if err1 != nil || err2 != nil || !oldLm.Equal(newLm) {
				c.log.Warnf("FileChangedProcessor: last-modified not match, old: %s, new: %s, id: %s", oldLm, newLm, c.id.String())
				c.discardChangedFile("file changed with last-modified not match")
			}
		}
	}
	return resp, nil
}

// NewFileChangedProcessor creates and returns a new instance of FileChangedProcessor with optional configuration options.
func NewFileChangedProcessor(opts ...FileChangeOption) Processor {
	p := &FileChangedProcessor{}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// parseLastModified parses the Last-Modified HTTP header into a time.Time object using the RFC1123 format.
// It returns an error if the header cannot be parsed or is empty.
func parseLastModified(header string) (time.Time, error) {
	lm, err := time.Parse(time.RFC1123, header)
	if err != nil {
		return time.Time{}, errors.New("last-modified not found")
	}
	return lm, nil
}
