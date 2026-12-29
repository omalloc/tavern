package sharedkv

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/storage/internal/lifecycle"
)

var _ storage.SharedKV = (*noneSharedKV)(nil)

type noneSharedKV struct {
	db   *pebble.DB
	gate lifecycle.Gate
	// Serialize each counter's read and write without blocking unrelated domains.
	counters [256]sync.Mutex
}

func (r *noneSharedKV) Close() error {
	return r.gate.Close(r.db.Close)
}

func (r *noneSharedKV) Get(_ context.Context, key []byte) ([]byte, error) {
	if !r.gate.Begin() {
		return nil, os.ErrClosed
	}
	defer r.gate.End()
	val, c, err := r.db.Get(key)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, storage.ErrKeyNotFound
		}
		return nil, err
	}

	defer func() { _ = c.Close() }()

	return bytes.Clone(val), nil
}

func (r *noneSharedKV) Set(_ context.Context, key []byte, val []byte) error {
	if !r.gate.Begin() {
		return os.ErrClosed
	}
	defer r.gate.End()
	return r.db.Set(key, val, pebble.NoSync)
}

func (r *noneSharedKV) Incr(_ context.Context, key []byte, delta uint32) (uint32, error) {
	return r.addCounter(key, int64(delta))
}

func (r *noneSharedKV) Decr(_ context.Context, key []byte, delta uint32) (uint32, error) {
	return r.addCounter(key, -int64(delta))
}

func (r *noneSharedKV) addCounter(key []byte, delta int64) (uint32, error) {
	if !r.gate.Begin() {
		return 0, os.ErrClosed
	}
	defer r.gate.End()
	mu := &r.counters[byte(crc32.ChecksumIEEE(key))]
	mu.Lock()
	defer mu.Unlock()

	current, err := r.readCounter(key)
	if err != nil && !errors.Is(err, pebble.ErrNotFound) {
		return 0, err
	}
	next := uint32(max(0, int64(current)+delta))
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], next)
	if err := r.db.Set(key, buf[:], pebble.NoSync); err != nil {
		return 0, err
	}
	return next, nil
}

func (r *noneSharedKV) GetCounter(_ context.Context, key []byte) (uint32, error) {
	if !r.gate.Begin() {
		return 0, os.ErrClosed
	}
	defer r.gate.End()
	return r.readCounter(key)
}

func (r *noneSharedKV) readCounter(key []byte) (uint32, error) {
	val, closer, err := r.db.Get(key)
	if err != nil {
		return 0, err
	}
	defer func() { _ = closer.Close() }()

	if len(val) != 4 {
		return 0, io.ErrUnexpectedEOF
	}
	return binary.BigEndian.Uint32(val), nil
}

func (r *noneSharedKV) Delete(_ context.Context, key []byte) error {
	if !r.gate.Begin() {
		return os.ErrClosed
	}
	defer r.gate.End()
	return r.db.Delete(key, pebble.NoSync)
}

func (r *noneSharedKV) DropPrefix(ctx context.Context, prefix []byte) error {
	if !r.gate.Begin() {
		return os.ErrClosed
	}
	defer r.gate.End()
	end := make([]byte, len(prefix))
	copy(end, prefix)
	end[len(end)-1]++

	return r.db.DeleteRange(prefix, end, pebble.NoSync)
}

func (r *noneSharedKV) Iterate(ctx context.Context, f func(key []byte, val []byte) error) error {
	if !r.gate.Begin() {
		return os.ErrClosed
	}
	defer r.gate.End()
	iter, err := r.db.NewIterWithContext(ctx, &pebble.IterOptions{})
	if err != nil {
		return err
	}

	defer func() { _ = iter.Close() }()

	for iter.First(); iter.Valid(); iter.Next() {
		value, err1 := iter.ValueAndErr()
		if err1 != nil {
			continue
		}
		if err1 = f(iter.Key(), value); err1 != nil {
			continue
		}
	}

	return nil
}

func (r *noneSharedKV) IteratePrefix(ctx context.Context, prefix []byte, f func(key []byte, val []byte) error) error {
	if !r.gate.Begin() {
		return os.ErrClosed
	}
	defer r.gate.End()
	iter, err := r.db.NewIterWithContext(ctx, &pebble.IterOptions{
		LowerBound: prefix,
		UpperBound: keyUpperBound(prefix),
	})
	if err != nil {
		return err
	}

	defer func() { _ = iter.Close() }()

	for iter.First(); iter.Valid(); iter.Next() {
		value, err1 := iter.ValueAndErr()
		if err1 != nil {
			continue
		}
		if err1 = f(iter.Key(), value); err1 != nil {
			continue
		}
	}

	return nil
}

func keyUpperBound(b []byte) []byte {
	end := make([]byte, len(b))
	copy(end, b)
	for i := len(end) - 1; i >= 0; i-- {
		end[i] = end[i] + 1
		if end[i] != 0 {
			return end[:i+1]
		}
	}
	return nil // no upper-bound
}

func newNoneKV(storePath string, opts *pebble.Options) (storage.SharedKV, error) {
	db, err := pebble.Open(storePath, opts)
	if err != nil {
		return nil, err
	}

	return &noneSharedKV{db: db}, nil
}
