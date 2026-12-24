package memory

import (
	"context"
	"io"
	"os"

	"github.com/omalloc/tavern/api/defined/v1/storage"
)

var _ storage.MigrationChunkWriter = (*chunkWriter)(nil)

// A migration buffer starts empty. Its capacity is a hard limit, even if
// the source grows between Stat and the last read.
type migrationBuffer struct {
	ctx  context.Context
	data []byte
}

func (b *migrationBuffer) Write(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) > cap(b.data)-len(b.data) {
		return 0, io.ErrShortWrite
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (w *chunkWriter) reserve(size uint64) (*entry, error) {
	m := w.bucket
	m.admit.Lock()
	defer m.admit.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := w.ctx.Err(); err != nil {
		return nil, err
	}
	if m.closed {
		return nil, os.ErrClosed
	}
	if _, ok := m.incoming[w.hash]; !ok {
		return nil, os.ErrNotExist
	}
	e := m.cache.Peek(w.hash)
	if e != nil && (e.stored || e.chunks[w.index] != nil) {
		return nil, os.ErrExist
	}
	if size > m.maxSize || (e != nil && e.size > m.maxSize-size) {
		return nil, io.ErrShortWrite
	}
	if err := m.makeRoom(w.ctx, w.hash, size); err != nil {
		return nil, err
	}
	if e != nil && m.cache.Peek(w.hash) != e {
		return nil, os.ErrNotExist
	}
	m.reserved += size
	return m.entry(w.hash), nil
}

// CopyChunk reserves the full file length before allocating. Only publish
// verified bytes, without holding either bucket lock during file I/O.
func (w *chunkWriter) CopyChunk(src io.Reader, size int64) (err error) {
	m := w.bucket
	if m == nil {
		return os.ErrClosed
	}
	if size < 0 || int64(int(size)) != size {
		return io.ErrShortWrite
	}
	n := uint64(size)
	e, err := w.reserve(n)
	if err != nil {
		return err
	}

	// Release on every exit. Transfer the charge to used under the same
	// lock only after an exact copy into the original, still-live entry.
	var ready *chunk
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.reserved -= n
		if ready == nil {
			return
		}
		switch {
		case w.ctx.Err() != nil:
			err = w.ctx.Err()
		case m.closed:
			err = os.ErrClosed
		case m.cache.Peek(w.hash) != e:
			err = os.ErrNotExist
		case e.stored || e.chunks[w.index] != nil:
			err = os.ErrExist
		default:
			e.chunks[w.index] = ready
			e.size += n
			m.used += n
		}
	}()

	buf := migrationBuffer{ctx: w.ctx, data: make([]byte, 0, int(size))}
	if _, err := io.Copy(&buf, src); err != nil {
		return err
	}
	if int64(len(buf.data)) != size {
		return io.ErrUnexpectedEOF
	}
	ready = &chunk{data: buf.data}
	return nil
}
