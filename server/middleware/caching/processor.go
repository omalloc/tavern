package caching

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/proxy"
)

// Processor defines the interface for caching processor middleware.
type Processor interface {
	// Lookup checks if the request hits the cache.
	Lookup(caching *Caching, req *http.Request) (bool, error)
	// PreRequest processes the request before sending it to the origin server.
	PreRequest(caching *Caching, req *http.Request) (*http.Request, error)
	// PostRequest processes the response received from the origin server.
	PostRequest(caching *Caching, req *http.Request, resp *http.Response) (*http.Response, error)
}

// ProcessorChain represents a chain of caching processors.
type ProcessorChain []Processor

// Lookup iterates through the processor chain to check for a cache hit.
func (pc *ProcessorChain) Lookup(caching *Caching, req *http.Request) (bool, error) {
	var err error
	for _, processor := range *pc {
		caching.hit, err = processor.Lookup(caching, req)
		if err != nil {
			return false, err
		}

		if !caching.hit {
			// TIPS: PRINT DEBUG CODE
			if caching.log.Enabled(log.LevelDebug) {
				typeof := reflect.TypeOf(processor).Elem()
				caching.log.Debugf("%s.Lookup() result %t", typeof.Name(), caching.hit)
			}
			return false, nil
		}
	}
	return true, nil
}

// PreRequest processes the request through the processor chain before sending it to the origin server.
func (pc *ProcessorChain) PreRequest(caching *Caching, req *http.Request) (*http.Request, error) {
	var err error
	for _, processor := range *pc {
		req, err = processor.PreRequest(caching, req)
		if err != nil {
			if caching.log.Enabled(log.LevelDebug) {
				typeof := reflect.TypeOf(processor).Elem()
				caching.log.Warnf("%s.Lookup() result %t", typeof.Name(), caching.hit)
			}
			return req, err
		}
	}
	return req, nil
}

// PostRequest processes the response through the processor chain after receiving it from the origin server.
func (pc *ProcessorChain) PostRequest(caching *Caching, req *http.Request, resp *http.Response) (*http.Response, error) {
	var err error
	for _, processor := range *pc {
		resp, err = processor.PostRequest(caching, req, resp)
		if err != nil {
			if caching.log.Enabled(log.LevelDebug) {
				typeof := reflect.TypeOf(processor).Elem()
				caching.log.Warnf("%s.PostRequst() error: %v", typeof.Name(), err)
			}
			return resp, err
		}
	}
	return resp, nil
}

func (pc *ProcessorChain) preCacheProcessor(proxyClient proxy.Proxy, store storage.Storage, opt *cachingOption, req *http.Request) (*Caching, error) {
	// Initialize the Caching struct with the request context, logger, proxy client, processor chain, and caching options.
	caching := &Caching{
		log:         log.Context(req.Context()),
		ctx:         req.Context(),
		proxyClient: proxyClient,
		processor:   pc,
		opt:         opt,
		req:         req,
	}

	objectID, err := newObjectIDFromRequest(req, "", opt.IncludeQueryInCacheKey)
	if err != nil {
		return caching, fmt.Errorf("failed new object-objectID from request err: %w", err)
	}
	caching.id = objectID
	caching.rootID = objectID

	// Select storage bucket by object ID
	// hashring or diskhash
	bucket := store.Select(req.Context(), objectID)
	if bucket == nil {
		// fallback EMPTY storage
		return caching, fmt.Errorf("failed select bucket for objectID: %s", objectID)
	}
	caching.bucket = bucket
	caching.observer, _ = store.(storage.AccessObserver)

	// lookup cache with cache-key
	md, err := bucket.Lookup(req.Context(), objectID)
	if bucket.Type() == storage.TypeEmpty || errors.Is(err, os.ErrClosed) {
		caching.cacheStatus = storage.BYPASS
		return caching, nil
	}

	// TODO: object pool for Caching struct

	caching.md = md
	caching.cacheStatus = storage.CacheMiss

	hit, err := pc.Lookup(caching, req)
	if err != nil {
		caching.log.Errorf("failed lookup cache err: %v", err)
	}
	caching.hit = hit

	return caching, nil
}

func (pc *ProcessorChain) postCacheProcessor(caching *Caching, req *http.Request, resp *http.Response) (*http.Response, error) {
	caching.setXCache(resp)

	if resp != nil && resp.Header != nil && caching.md != nil {
		resp.Header.Set("Age", strconv.FormatInt(time.Now().Unix()-caching.md.RespUnix, 10))
		resp.Header.Set("Date", time.Unix(caching.md.RespUnix, 0).Local().UTC().Format(http.TimeFormat))
		resp.Header.Set("Expires", time.Unix(caching.md.ExpiresAt, 0).Local().UTC().Format(http.TimeFormat))
	}

	if caching.cacheable {
		if caching.rootmd != nil {
			if err := caching.storeRootMetadata(); err != nil {
				caching.log.Errorf("failed to store Vary root metadata: %v", err)
				caching.cacheable = false
			}
		}

		// HEAD request need store metadata
		if caching.cacheable && req.Method == http.MethodHead {
			if err := caching.bucket.Store(caching.req.Context(), caching.md); err != nil {
				caching.log.Errorf("failed to store cache metadata: %v", err)
			}
		}
	}

	// FETCH request
	if resp != nil && caching.prefetch {
		_, _ = io.Copy(io.Discard, resp.Body)
	}

	// incr index ref count.
	caching.bucket.Touch(caching.ctx, caching.id)
	if caching.observer != nil && req.Method == http.MethodGet && !caching.prefetch &&
		resp != nil && resp.Body != nil && resp.StatusCode == http.StatusOK &&
		(caching.hit || caching.cacheable) {
		if done := caching.observer.OnAccess(caching.bucket, caching.id); done != nil {
			resp.Body = &observedBody{ReadCloser: resp.Body, length: resp.ContentLength, done: done}
		}
	}

	return resp, nil
}

// String returns a string representation of the processor chain.
func (pc *ProcessorChain) String() string {
	sb := strings.Builder{}
	for i, processor := range *pc {
		if i > 0 {
			sb.WriteString(" -> ")
		}
		typeof := reflect.TypeOf(processor).Elem()
		sb.WriteString(typeof.Name())
	}
	return sb.String()
}

// NewProcessorChain creates a new ProcessorChain with the given processors.
func NewProcessorChain(processors ...Processor) *ProcessorChain {
	pc := ProcessorChain(processors)
	return &pc
}

// fill removes any nil processors from the chain.
func (pc *ProcessorChain) fill() *ProcessorChain {
	*pc = slices.DeleteFunc(*pc, func(p Processor) bool {
		return p == nil
	})
	return pc
}

// The async writer commits on Close. Count a fill only after that boundary.
type observedBody struct {
	io.ReadCloser
	length, n   int64
	eof, failed bool
	done        func()
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	if err != nil {
		b.eof = err == io.EOF
		b.failed = err != io.EOF
	}
	return n, err
}

func (b *observedBody) WriteTo(w io.Writer) (int64, error) {
	n, err := io.Copy(w, b.ReadCloser)
	b.n += n
	b.eof = err == nil
	b.failed = err != nil
	return n, err
}

func (b *observedBody) Close() error {
	if b.done == nil {
		return nil
	}
	done := b.done
	b.done = nil
	err := b.ReadCloser.Close()
	if err == nil && !b.failed && (b.n == b.length || b.length < 0 && b.eof) {
		done()
	}
	return err
}
