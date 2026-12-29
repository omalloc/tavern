package nutsdb

import (
	"bytes"
	"context"

	"github.com/nutsdb/nutsdb"
	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/pkg/encoding"
	"github.com/omalloc/tavern/storage/indexdb"
)

var _ storage.IndexDB = (*NutsDB)(nil)

type dbOptions struct {
	// add options here in the future
}

type NutsDB struct {
	codec  encoding.Codec
	db     *nutsdb.DB
	bucket string
}

func init() {
	indexdb.Register("nutsdb", NewNutsDB)
}

func NewNutsDB(path string, option storage.Option) (storage.IndexDB, error) {
	var opts dbOptions
	if err := option.Unmarshal(&opts); err != nil {
		return nil, err
	}
	options := nutsdb.DefaultOptions
	options.SyncEnable = false
	options.RWMode = nutsdb.MMap

	db, err := nutsdb.Open(
		options,
		nutsdb.WithDir(path),
	)
	if err != nil {
		return nil, err
	}

	n := &NutsDB{
		codec:  option.Codec(),
		db:     db,
		bucket: "default",
	}

	_ = db.Update(func(tx *nutsdb.Tx) error {
		_ = tx.NewBucket(nutsdb.DataStructureBTree, n.bucket)
		return nil
	})

	return n, nil
}

// Close implements [storage.IndexDB].
func (n *NutsDB) Close() error {
	return n.db.Close()
}

// Delete implements [storage.IndexDB].
func (n *NutsDB) Delete(ctx context.Context, key []byte) error {
	return n.db.Update(func(tx *nutsdb.Tx) error {
		return tx.Delete(n.bucket, key)
	})
}

// Exist implements [storage.IndexDB].
func (n *NutsDB) Exist(ctx context.Context, key []byte) bool {
	var ret bool
	if err := n.db.View(func(tx *nutsdb.Tx) error {
		v, err := tx.Get(n.bucket, key)
		if err != nil {
			return err
		}
		if v != nil {
			ret = true
		}
		return nil
	}); err != nil {
		return false
	}
	return ret
}

// Expired implements [storage.IndexDB].
func (n *NutsDB) Expired(ctx context.Context, f storage.IterateFunc) error {
	return nil
}

// GC implements [storage.IndexDB].
func (n *NutsDB) GC(ctx context.Context) error {
	return nil
}

// Get implements [storage.IndexDB].
func (n *NutsDB) Get(ctx context.Context, key []byte) (*object.Metadata, error) {
	var meta object.Metadata
	if err := n.db.View(func(tx *nutsdb.Tx) error {
		v, err := tx.Get(n.bucket, key)
		if err != nil {
			return err
		}
		if v != nil {
			return n.codec.Unmarshal(v, &meta)
		}
		return nil
	}); err != nil {
		if nutsdb.IsKeyNotFound(err) {
			return nil, storage.ErrKeyNotFound
		}
		return nil, err
	}
	return &meta, nil
}

// Iterate implements [storage.IndexDB].
func (n *NutsDB) Iterate(ctx context.Context, prefix []byte, f storage.IterateFunc) error {
	// Callbacks may acquire a bucket lock or write to this DB. Release NutsDB's
	// read transaction before invoking them, keeping only one page in memory.
	type entry struct {
		key []byte
		md  *object.Metadata
	}
	page := make([]entry, 0, 128)
	start := prefix
	for {
		page = page[:0]
		var next []byte
		err := n.db.View(func(tx *nutsdb.Tx) error {
			it := nutsdb.NewIterator(tx, n.bucket, nutsdb.IteratorOptions{})
			if it == nil {
				return nil
			}
			defer it.Release()
			if len(start) != 0 {
				it.Seek(start)
			}
			for ; it.Valid() && bytes.HasPrefix(it.Key(), prefix); it.Next() {
				if len(page) == cap(page) {
					next = bytes.Clone(it.Key())
					break
				}
				buf, err := it.Value()
				if err != nil {
					continue
				}
				md := &object.Metadata{}
				if n.codec.Unmarshal(buf, md) == nil {
					page = append(page, entry{bytes.Clone(it.Key()), md})
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, e := range page {
			if !f(e.key, e.md) {
				return nil
			}
		}
		if next == nil {
			return nil
		}
		start = next
	}
}

// Set implements [storage.IndexDB].
func (n *NutsDB) Set(ctx context.Context, key []byte, val *object.Metadata) error {
	return n.db.Update(func(tx *nutsdb.Tx) error {
		buf, err := n.codec.Marshal(val)
		if err != nil {
			return err
		}
		return tx.Put(n.bucket, key, buf, 0)
	})
}
