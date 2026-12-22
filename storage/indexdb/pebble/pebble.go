package pebble

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/log"
	"github.com/omalloc/tavern/pkg/encoding"
	"github.com/omalloc/tavern/storage/indexdb"
	"github.com/omalloc/tavern/storage/internal/lifecycle"
)

var _ storage.IndexDB = (*PebbleDB)(nil)

type PebbleDB struct {
	codec         encoding.Codec
	db            *pebble.DB
	writeMode     *pebble.WriteOptions
	skipErrRecord bool
	gate          lifecycle.Gate
}

func init() {
	indexdb.Register("pebble", New)
}

// Get implements storage.IndexDB.
func (p *PebbleDB) Get(ctx context.Context, key []byte) (*object.Metadata, error) {
	if !p.gate.Begin() {
		return nil, os.ErrClosed
	}
	defer p.gate.End()
	buf, closer, err := p.db.Get(key)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, storage.ErrKeyNotFound
		}
		return nil, err
	}
	defer closer.Close()

	meta := &object.Metadata{}
	err = p.codec.Unmarshal(buf, meta)
	return meta, err
}

// Set implements storage.IndexDB.
func (p *PebbleDB) Set(ctx context.Context, key []byte, val *object.Metadata) error {
	if !p.gate.Begin() {
		return os.ErrClosed
	}
	defer p.gate.End()
	buf, err := p.codec.Marshal(val)
	if err != nil {
		return err
	}

	return p.db.Set(key, buf, p.writeMode)
}

// Iterate implements storage.IndexDB.
func (p *PebbleDB) Iterate(ctx context.Context, prefix []byte, f storage.IterateFunc) error {
	if !p.gate.Begin() {
		return os.ErrClosed
	}
	defer p.gate.End()
	iter, err := p.db.NewIter(&pebble.IterOptions{})
	if err != nil {
		return err
	}
	defer iter.Close()

	if p.skipErrRecord {
		for iter.First(); iter.Valid(); iter.Next() {
			buf, err1 := iter.ValueAndErr()
			if err1 != nil {
				continue
			}

			meta := &object.Metadata{}
			if err = p.codec.Unmarshal(buf, meta); err != nil {
				continue
			}
			f(iter.Key(), meta)
		}
		return nil
	}

	for iter.First(); iter.Valid(); iter.Next() {
		buf, err1 := iter.ValueAndErr()
		if err1 != nil {
			return err
		}

		meta := &object.Metadata{}
		if err = p.codec.Unmarshal(buf, meta); err != nil {
			return err
		}

		f(iter.Key(), meta)
	}
	return nil
}

// Delete implements storage.IndexDB.
func (p *PebbleDB) Delete(ctx context.Context, key []byte) error {
	if !p.gate.Begin() {
		return os.ErrClosed
	}
	defer p.gate.End()
	return p.db.Delete(key, p.writeMode)
}

// Exist implements storage.IndexDB.
func (p *PebbleDB) Exist(ctx context.Context, key []byte) bool {
	if !p.gate.Begin() {
		return false
	}
	defer p.gate.End()
	_, closer, err := p.db.Get(key)
	if err != nil {
		return false
	}
	_ = closer.Close()
	return true
}

// Expired implements storage.IndexDB.
func (p *PebbleDB) Expired(ctx context.Context, f storage.IterateFunc) error {
	panic("unimplemented")
}

// Close implements storage.IndexDB.
func (p *PebbleDB) Close() error {
	return p.gate.Close(func() error {
		_ = p.db.Flush()
		return p.db.Close()
	})
}

// GC implements storage.IndexDB.
func (p *PebbleDB) GC(ctx context.Context) error {
	return nil
}

// pebbleOption  Options for pebble
type pebbleOption struct {
	CacheSize          int  `json:"cache_size" yaml:"cache_size"`
	MemTableSize       int  `json:"mem_table_size" yaml:"mem_table_size"`
	BytesPerSync       int  `json:"bytes_per_sync" yaml:"bytes_per_sync"`
	WalBytesPerSync    int  `json:"wal_bytes_per_sync" yaml:"wal_bytes_per_sync"`
	WalMinSyncInterval int  `json:"wal_min_sync_interval" yaml:"wal_min_sync_interval"`
	WriteSyncMode      bool `json:"write_sync_mode" yaml:"write_sync_mode"`
}

func New(path string, option storage.Option) (storage.IndexDB, error) {
	var pebbleOption pebbleOption
	if err := option.Unmarshal(&pebbleOption); err != nil {
		log.Warnf("pebble option unmarshal failed, use default config: %v", err)
		// defualt config.
		defOpt := pebble.DefaultOptions()
		pebbleOption.WriteSyncMode = true
		pebbleOption.CacheSize = int(defOpt.CacheSize)
		pebbleOption.MemTableSize = int(defOpt.MemTableSize)
		pebbleOption.BytesPerSync = int(defOpt.BytesPerSync)
		pebbleOption.WalBytesPerSync = int(defOpt.WALBytesPerSync)
		pebbleOption.WalMinSyncInterval = 0
	}

	var FS = vfs.Default
	if path == storage.TypeInMemory {
		path = ""
		FS = vfs.NewMem()
	}

	pdb, err := pebble.Open(path, &pebble.Options{
		Logger:          log.NewHelper(log.NewFilter(log.GetLogger(), log.FilterLevel(log.LevelWarn))),
		FS:              FS,
		CacheSize:       int64(pebbleOption.CacheSize),
		MemTableSize:    uint64(pebbleOption.MemTableSize),
		BytesPerSync:    pebbleOption.BytesPerSync,
		WALBytesPerSync: pebbleOption.WalBytesPerSync,
		WALMinSyncInterval: func() time.Duration {
			return time.Duration(pebbleOption.WalMinSyncInterval) * time.Second
		},
	})
	if err != nil {
		return nil, err
	}

	// write options
	writeMode := pebble.Sync
	if !pebbleOption.WriteSyncMode {
		writeMode = pebble.NoSync
	}

	return &PebbleDB{
		codec:         option.Codec(),
		db:            pdb,
		writeMode:     writeMode, // 是否异步写操作
		skipErrRecord: true,
	}, nil
}
