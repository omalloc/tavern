package storage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"

	v1 "github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
)

// Only this record makes a physical file set visible to readers.
type replicaRecord struct {
	Meta      *object.Metadata
	Version   string
	Hot, Warm *object.ID
	CoolUntil int64
}

func recordKey(id *object.ID) []byte {
	return []byte(id.Path() + "\x00" + id.Ext())
}

func physicalID(id *object.ID) *object.ID {
	return object.NewVirtualID(id.Path(), "wb/"+rand.Text()+"/"+id.Ext())
}

func logicalID(id *object.ID) *object.ID {
	suffix, ok := strings.CutPrefix(id.Ext(), "wb/")
	if !ok {
		return nil
	}
	_, variant, ok := strings.Cut(suffix, "/")
	if !ok {
		return nil
	}
	return object.NewVirtualID(id.Path(), variant)
}

func sameID(a, b *object.ID) bool { return a != nil && b != nil && a.Hash() == b.Hash() }

func (c *catalog) get(id *object.ID) (*replicaRecord, error) {
	data, closer, err := c.db.Get(recordKey(id))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, v1.ErrKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var rec replicaRecord
	if err = json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	if rec.Meta == nil || !sameID(rec.Meta.ID, id) {
		return nil, errors.New("invalid writeback catalog entry")
	}
	return &rec, nil
}

func (c *catalog) put(r *replicaRecord) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return c.db.Set(recordKey(r.Meta.ID), data, pebble.Sync)
}

func (b *writebackBucket) begin() bool {
	b.cat.gate.RLock()
	if b.cat.offline || b.s.ctx.Err() != nil {
		b.cat.gate.RUnlock()
		return false
	}
	b.lock.Lock()
	return true
}

func (b *writebackBucket) end() {
	b.lock.Unlock()
	b.cat.gate.RUnlock()
}

// PURGE serializes with publication. The epoch also fences fills that have
// not created a catalog entry yet. No queued task is replayed after restart.
func (s *writebackStorage) PURGE(url string, ctrl v1.PurgeControl) error {
	if s.ctx.Err() != nil {
		return os.ErrClosed
	}
	if url == "" || strings.ContainsRune(url, 0) {
		return errors.New("invalid writeback purge key")
	}
	key := url
	if !ctrl.Dir {
		key += "\x00"
		b := s.route(s.ctx, object.NewID(url))
		ok, err := s.purgePrefix(b.cat, []byte(key), ctrl.Hard, b.lock)
		if err == nil && !ok {
			return v1.ErrKeyNotFound
		}
		return err
	}
	found := false
	for _, c := range s.catalog {
		ok, err := s.purgePrefix(c, []byte(key), ctrl.Hard, nil)
		if err != nil {
			return err
		}
		found = found || ok
	}
	if !found {
		return v1.ErrKeyNotFound
	}
	return nil
}

func (s *writebackStorage) purgePrefix(c *catalog, prefix []byte, hard bool, lock *rootLock) (bool, error) {
	c.gate.Lock()
	defer c.gate.Unlock()
	if c.offline {
		return false, os.ErrClosed
	}
	if lock != nil {
		lock.epoch.Add(1)
	} else {
		for i := range c.locks {
			c.locks[i].epoch.Add(1)
		}
	}
	it, err := c.db.NewIter(&pebble.IterOptions{LowerBound: prefix})
	if err != nil {
		return false, err
	}
	defer it.Close()
	found := false
	for ok := it.First(); ok && bytes.HasPrefix(it.Key(), prefix); ok = it.Next() {
		var r replicaRecord
		raw, err := it.ValueAndErr()
		if err != nil {
			return found, err
		}
		if err = json.Unmarshal(raw, &r); err != nil {
			return found, err
		}
		if r.Meta == nil || r.Meta.ID == nil {
			return found, errors.New("invalid purge record")
		}
		found = true
		if hard {
			if err = c.db.Delete(it.Key(), pebble.Sync); err != nil {
				return found, err
			}
			s.route(s.ctx, r.Meta.ID).removeFiles(&r)
		} else {
			r.Meta.ExpiresAt = time.Now().Unix() - 1
			r.Version = rand.Text()
			if err = c.put(&r); err != nil {
				return found, err
			}
		}
	}
	return found, it.Error()
}

func (b *writebackBucket) removeFiles(r *replicaRecord) {
	if r.Hot != nil {
		b.cleanup(b.Bucket, r.Hot)
	}
	if r.Warm != nil {
		b.cleanup(b.warm, r.Warm)
	}
}

func (b *writebackBucket) cleanup(target v1.Bucket, id *object.ID) {
	err := target.Discard(context.Background(), id)
	if err != nil && !errors.Is(err, v1.ErrKeyNotFound) {
		b.s.log.Warnf("remove replica %s on %s: %v", id.HashStr(), target.ID(), err)
	}
}
