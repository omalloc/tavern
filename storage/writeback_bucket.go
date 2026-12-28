package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
	"os"
	"strings"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/kelindar/bitmap"

	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
)

var _ v1.StagedFill = (*writebackBucket)(nil)
var _ v1.Bucket = (*writebackBucket)(nil)

type writebackBucket struct {
	v1.Bucket // physical SSD
	warm      v1.Bucket
	selected  *object.ID
	s         *writebackStorage
	cat       *catalog
	lock      *rootLock
	epoch     uint64
	fromWarm  atomic.Bool
	seen      map[object.IDHash]string
	pending   *object.ID
	aborted   bool
	chunks    bitmap.Bitmap
}

var errSuperseded = errors.New("writeback: superseded cache operation")

func (b *writebackBucket) StoreType() string {
	if b.fromWarm.Load() {
		return v1.TypeWarm
	}
	return v1.TypeHot
}

func (b *writebackBucket) remember(id *object.ID, version string) {
	if b.seen == nil {
		b.seen = make(map[object.IDHash]string)
	}
	b.seen[id.Hash()] = version
}

func (b *writebackBucket) Lookup(_ context.Context, id *object.ID) (*object.Metadata, error) {
	if !b.begin() {
		return nil, os.ErrClosed
	}
	defer b.end()
	r, err := b.cat.get(id)
	if err != nil {
		return nil, err
	}
	if v, ok := b.seen[id.Hash()]; ok && v != r.Version {
		return nil, errSuperseded
	}
	b.remember(id, r.Version)
	b.fromWarm.Store(r.Hot == nil && r.Warm != nil)
	return r.Meta, nil
}

func (b *writebackBucket) Exist(ctx context.Context, key []byte) bool {
	// Select binds a bucket to the root key. Variant lookups use Lookup.
	if !bytes.Equal(key, b.selected.Bytes()) || !b.begin() {
		return false
	}
	defer b.end()
	_, err := b.cat.get(b.selected)
	return err == nil
}

func (b *writebackBucket) Touch(ctx context.Context, id *object.ID) {
	if !b.begin() {
		return
	}
	defer b.end()
	r, err := b.cat.get(id)
	if err != nil || r.Version != b.seen[id.Hash()] {
		return
	}
	if r.Hot != nil {
		b.Bucket.Touch(ctx, r.Hot)
	} else if r.Warm != nil {
		b.warm.Touch(ctx, r.Warm)
	}
}

func (b *writebackBucket) ReadChunkFile(ctx context.Context, id *object.ID, index uint32) (v1.File, string, error) {
	if !b.begin() {
		return nil, "", os.ErrClosed
	}
	defer b.end()
	r, err := b.cat.get(id)
	if errors.Is(err, v1.ErrKeyNotFound) {
		return nil, "", os.ErrNotExist
	}
	if err != nil {
		return nil, "", err
	}
	if v, ok := b.seen[id.Hash()]; ok && r.Version != v {
		return nil, "", errSuperseded
	}
	if !r.Meta.Chunks.Contains(index) {
		return nil, "", os.ErrNotExist
	}
	if r.Hot != nil {
		f, path, e := openChunk(ctx, b.Bucket, r.Hot, r.Meta, index)
		if e == nil || r.Warm == nil {
			return f, path, e
		}
		if errors.Is(e, os.ErrNotExist) || errors.Is(e, io.ErrUnexpectedEOF) {
			stale := r.Hot
			r.Hot = nil
			if err = b.cat.put(r); err != nil {
				return nil, "", err
			}
			b.cleanup(b.Bucket, stale)
		}
	}
	if r.Warm != nil {
		b.fromWarm.Store(true)
		return openChunk(ctx, b.warm, r.Warm, r.Meta, index)
	}
	return nil, "", os.ErrNotExist
}

func openChunk(ctx context.Context, src v1.Bucket, phys *object.ID, md *object.Metadata, index uint32) (v1.File, string, error) {
	f, path, err := src.ReadChunkFile(ctx, phys, index)
	if err != nil {
		return nil, path, err
	}
	info, err := f.Stat()
	offset := uint64(index) * md.BlockSize
	if err == nil && (offset >= md.Size || uint64(info.Size()) != min(md.BlockSize, md.Size-offset)) {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		_ = f.Close()
		return nil, path, err
	}
	return f, path, nil
}

type stagedChunk struct {
	io.WriteCloser
	b     *writebackBucket
	index uint32
	phys  *object.ID
}

func (w *stagedChunk) Close() error {
	if err := w.WriteCloser.Close(); err != nil {
		return err
	}
	b := w.b
	b.lock.Lock()
	defer b.lock.Unlock()
	if b.aborted || b.pending != w.phys || b.epoch != b.lock.epoch.Load() {
		_ = os.Remove(w.phys.WPathSlice(b.Path(), w.index))
		return errSuperseded
	}
	b.chunks.Set(w.index)
	return nil
}

func (b *writebackBucket) WriteChunkFile(ctx context.Context, id *object.ID, i uint32) (io.WriteCloser, string, error) {
	if !b.begin() {
		return nil, "", os.ErrClosed
	}
	if b.aborted || b.epoch != b.lock.epoch.Load() {
		b.end()
		return nil, "", errSuperseded
	}
	if b.pending == nil {
		b.pending = physicalID(id)
	}
	phys := b.pending
	b.end()
	if !sameID(logicalID(phys), id) {
		return nil, "", errSuperseded
	}
	f, path, err := b.Bucket.WriteChunkFile(ctx, phys, i)
	if err != nil {
		return nil, path, err
	}
	return &stagedChunk{WriteCloser: f, b: b, phys: phys, index: i}, path, nil
}

func (b *writebackBucket) Store(ctx context.Context, md *object.Metadata) error {
	if !b.begin() {
		return os.ErrClosed
	}
	defer b.end()
	if b.aborted || b.epoch != b.lock.epoch.Load() {
		return errSuperseded
	}
	old, err := b.cat.get(md.ID)
	if err != nil && !errors.Is(err, v1.ErrKeyNotFound) {
		return err
	}
	if old != nil && old.Version != b.seen[md.ID.Hash()] || old == nil && b.seen[md.ID.Hash()] != "" {
		return errSuperseded
	}
	r := &replicaRecord{Meta: md.Clone(), Version: rand.Text()}
	for _, name := range []string{"X-Protocol", "X-Protocol-Cache", "X-Protocol-Request-Id"} {
		r.Meta.Headers.Del(name)
	}
	if b.pending != nil && sameID(logicalID(b.pending), md.ID) {
		r.Hot = b.pending
		// Preserve already cached ranges only with a matching strong validator.
		if old != nil && old.Hot != nil && old.Meta.Size == md.Size && old.Meta.BlockSize == md.BlockSize {
			if tag := md.Headers.Get("ETag"); strings.HasPrefix(tag, `"`) && tag == old.Meta.Headers.Get("ETag") {
				old.Meta.Chunks.Range(func(i uint32) {
					if !b.chunks.Contains(i) && os.Link(old.Hot.WPathSlice(b.Path(), i), r.Hot.WPathSlice(b.Path(), i)) == nil {
						b.chunks.Set(i)
					}
				})
			}
		}
		r.Meta.Chunks = b.chunks.Clone(nil)
		if err := storePhysical(ctx, b.Bucket, r.Hot, r.Meta); err != nil {
			return err
		}
	} else if !md.IsVary() && md.Chunks.Count() == 0 {
		// HEAD or a range with no complete chunk has no data to publish.
		return nil
	} else if old != nil && !md.IsVary() {
		// A 304 changes freshness for both replicas.
		r.Hot, r.Warm, r.CoolUntil = old.Hot, old.Warm, old.CoolUntil
		r.Meta.Chunks = old.Meta.Chunks
	} else if !md.IsVary() && md.Chunks.Count() != 0 {
		return errors.New("writeback: uncommitted chunks")
	}
	if err := b.cat.put(r); err != nil {
		if r.Hot == b.pending && b.pending != nil {
			b.cleanup(b.Bucket, b.pending)
		}
		return err
	}
	if b.pending != nil && r.Hot == b.pending {
		b.pending = nil
		b.chunks = nil
	}
	b.remember(md.ID, r.Version)
	if old != nil && r.Hot != nil && !sameID(old.Hot, r.Hot) {
		b.removeFiles(old)
	}
	return nil
}

func storePhysical(ctx context.Context, dst v1.Bucket, phys *object.ID, md *object.Metadata) error {
	snapshot := md.Clone()
	snapshot.ID = phys
	snapshot.VirtualKey = nil
	return dst.Store(ctx, snapshot)
}

func (b *writebackBucket) Discard(ctx context.Context, id *object.ID) error {
	if !b.begin() {
		return os.ErrClosed
	}
	defer b.end()
	if b.aborted || b.epoch != b.lock.epoch.Load() {
		return errSuperseded
	}
	r, err := b.cat.get(id)
	if err != nil {
		return err
	}
	if v, ok := b.seen[id.Hash()]; ok && r.Version != v {
		return errSuperseded
	}
	if r.Meta.IsVary() {
		b.epoch = b.lock.epoch.Add(1)
		for _, key := range r.Meta.VirtualKey {
			child := object.NewVirtualID(id.Path(), key)
			variant, e := b.cat.get(child)
			if errors.Is(e, v1.ErrKeyNotFound) {
				continue
			}
			if e != nil {
				return e
			}
			if e = b.cat.db.Delete(recordKey(child), pebble.Sync); e != nil {
				return e
			}
			delete(b.seen, child.Hash())
			b.removeFiles(variant)
		}
	}
	if err = b.cat.db.Delete(recordKey(id), pebble.Sync); err != nil {
		return err
	}
	delete(b.seen, id.Hash())
	b.removeFiles(r)
	return nil
}

func (b *writebackBucket) DiscardWithMetadata(ctx context.Context, m *object.Metadata) error {
	return b.Discard(ctx, m.ID)
}
func (b *writebackBucket) DiscardWithMessage(ctx context.Context, id *object.ID, _ string) error {
	return b.Discard(ctx, id)
}
func (b *writebackBucket) Remove(ctx context.Context, id *object.ID) error { return b.Discard(ctx, id) }

// Background refreshes share the read version but never the pending file set.
func (b *writebackBucket) ForkFill() v1.Bucket {
	b.lock.Lock()
	defer b.lock.Unlock()
	return &writebackBucket{Bucket: b.Bucket, warm: b.warm, selected: b.selected, s: b.s,
		cat: b.cat, lock: b.lock, epoch: b.epoch, seen: maps.Clone(b.seen)}
}

func (b *writebackBucket) AbortFill() {
	b.lock.Lock()
	defer b.lock.Unlock()
	if b.aborted {
		return
	}
	b.aborted = true
	if b.pending != nil {
		b.chunks.Range(func(i uint32) { _ = os.Remove(b.pending.WPathSlice(b.Path(), i)) })
	}
}
