package iobuf

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"time"
)

// writeJob carries one chunk of data to be written to disk by the background writer
// goroutine in [savepartAsyncReader].
type writeJob struct {
	buf    []byte
	bitIdx uint32
	pos    uint64
	eof    bool
}

// savepartAsyncReader decouples disk writes from the read path by shunting complete
// blocks through a buffered channel to a dedicated writer goroutine. This prevents
// slow disk I/O from blocking the upstream body read.
//
// Like [savepartReader], it splits the incoming stream into fixed-size blocks and
// fires an onSuccess callback per block. The difference is that the callback is
// invoked from the background goroutine rather than inline in Read.
type savepartAsyncReader struct {
	R io.ReadCloser

	skip      bool
	eof       bool
	closed    bool
	pos       uint64
	blockSize uint64
	buf       *bytes.Buffer

	// async write
	onWait   func(float64)
	writeCh  chan writeJob
	writeWg  sync.WaitGroup
	writeErr error
	writeMu  sync.Mutex

	// events
	onSuccess EventSuccess
	onError   EventError
	onClose   EventClose
}

func (s *savepartAsyncReader) startWriter() {
	s.writeWg.Go(func() {
		for job := range s.writeCh {
			if err := s.onSuccess(job.buf, job.bitIdx, job.pos, job.eof); err != nil {
				s.writeMu.Lock()
				if s.writeErr == nil {
					s.writeErr = err
				}
				s.writeMu.Unlock()
				s.onError(err)
			}
		}
	})
}

func (s *savepartAsyncReader) Read(p []byte) (n int, err error) {
	// check for previous write errors
	s.writeMu.Lock()
	if s.writeErr != nil {
		err := s.writeErr
		s.writeMu.Unlock()
		return 0, err
	}
	s.writeMu.Unlock()

	n, err = s.R.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			if flushErr := s.flush(p, n, true); flushErr != nil {
				s.onError(flushErr)
			}
			return n, io.EOF
		}
		s.onError(err)
		return 0, err
	}

	if flushErr := s.flush(p, n, false); flushErr != nil {
		s.onError(flushErr)
		return n, flushErr
	}
	return
}

func (s *savepartAsyncReader) Close() error {
	if !s.closed {
		s.closed = true
		close(s.writeCh)
		s.writeWg.Wait() // wait for pending writes
		if s.onClose != nil {
			s.onClose(s.eof)
		}
	}
	return s.R.Close()
}

func (s *savepartAsyncReader) flush(data []byte, realLen int, eof bool) error {
	datalen := uint64(realLen)
	datapos := uint64(0)
	remaining := datalen

	for remaining > 0 {
		from := s.pos % s.blockSize
		to := s.blockSize - from

		if s.skip {
			if from != 0 {
				skip := min(to, remaining)
				datapos += skip
				remaining = datalen - datapos
				s.pos += skip
				continue
			}
			s.skip = false
			continue
		}

		if uint64(s.buf.Len()) == s.blockSize {
			if err := s.enqueueWrite(eof); err != nil {
				return err
			}
		}

		tow := min(to, remaining)
		s.buf.Write(data[datapos : datapos+tow])
		datapos += tow
		s.pos += tow
		remaining = datalen - datapos
	}

	if eof && remaining == 0 {
		return s.enqueueWrite(eof)
	}
	return nil
}

func (s *savepartAsyncReader) enqueueWrite(eof bool) error {
	s.eof = eof
	buflen := s.buf.Len()
	if buflen <= 0 {
		return nil
	}

	// copy buffer for async processing
	bufCopy := make([]byte, buflen)
	copy(bufCopy, s.buf.Bytes())

	mod := uint32((s.pos - uint64(buflen)) / s.blockSize)

	select {
	case s.writeCh <- writeJob{buf: bufCopy, bitIdx: mod, pos: s.pos, eof: eof}:
	default:
		start := time.Now()
		s.writeCh <- writeJob{buf: bufCopy, bitIdx: mod, pos: s.pos, eof: eof}
		if s.onWait != nil {
			s.onWait(time.Since(start).Seconds())
		}
	}

	s.buf.Reset()
	return nil
}

// SavepartAsyncReader is the asynchronous variant of [SavepartReader]. It reads from r
// in fixed blockSize chunks and sends complete blocks to a background goroutine via a
// buffered channel. The onSuccess callback runs on the writer goroutine.
//
// startAt is the byte offset to skip (e.g. from a Range request). writeQueueSize
// controls channel buffer depth (defaults to 16 when <= 0).
//
// Used in the caching middleware's production path to buffer short disk stalls.
// A full queue applies backpressure to the upstream reader.
func SavepartAsyncReader(r io.ReadCloser, blockSize uint64, startAt uint,
	flushBuffer EventSuccess, flushFailed EventError, cleanup EventClose,
	writeQueueSize int) io.ReadCloser {

	return SavepartAsyncReaderWithWait(r, blockSize, startAt, flushBuffer, flushFailed, cleanup, writeQueueSize, nil)
}

// SavepartAsyncReaderWithWait reports seconds blocked by a full write queue.
func SavepartAsyncReaderWithWait(r io.ReadCloser, blockSize uint64, startAt uint,
	flushBuffer EventSuccess, flushFailed EventError, cleanup EventClose,
	writeQueueSize int, onWait func(float64)) io.ReadCloser {
	if writeQueueSize <= 0 {
		writeQueueSize = 16 // default buffer size
	}

	skip := startAt > 0
	reader := &savepartAsyncReader{
		R:         r,
		skip:      skip,
		pos:       uint64(startAt),
		blockSize: blockSize,
		onSuccess: flushBuffer,
		onWait:    onWait,
		onError:   flushFailed,
		onClose:   cleanup,
		buf:       bytes.NewBuffer(make([]byte, 0, blockSize)),
		writeCh:   make(chan writeJob, writeQueueSize),
	}
	reader.startWriter()
	return reader
}
