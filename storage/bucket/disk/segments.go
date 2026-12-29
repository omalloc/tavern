package disk

import (
	"sync"

	"github.com/omalloc/tavern/api/defined/v1/storage"
	"github.com/omalloc/tavern/api/defined/v1/storage/object"
	"github.com/omalloc/tavern/contrib/container/list"
	"github.com/omalloc/tavern/pkg/algorithm/lru"
)

// A writeback SSD keeps each mark in exactly one queue. Other buckets
// retain the existing frequency index.
type objectIndex interface {
	Get(object.IDHash) *storage.Mark
	Peek(object.IDHash) *storage.Mark
	Len() int
	Remove(object.IDHash) bool
	TopK(int) []object.IDHash
	LeastUsed(object.IDHash) (object.IDHash, bool)
}

type frequencyIndex = lru.Cache[object.IDHash, storage.Mark]

var _ objectIndex = (*frequencyIndex)(nil)
var _ objectIndex = (*segments)(nil)

type resident struct {
	key       object.IDHash
	mark      storage.Mark
	bytes     uint64
	protected bool
}

type segments struct {
	mu                          sync.Mutex
	entries                     map[object.IDHash]*list.Element[*resident]
	window, protected           list.List[*resident]
	windowBytes, protectedBytes uint64
	windowLimit, protectedLimit uint64
}

func newSegments(total uint64) *segments {
	return &segments{entries: make(map[object.IDHash]*list.Element[*resident]), windowLimit: total / 4, protectedLimit: total / 5 * 3}
}

func (s *segments) track(md *object.Metadata) bool {
	key := md.ID.Hash()
	size := uint64(md.Chunks.Count()) * md.BlockSize
	if md.BlockSize != 0 && md.Size%md.BlockSize != 0 && md.Chunks.Contains(uint32(md.Size/md.BlockSize)) {
		size -= md.BlockSize - md.Size%md.BlockSize
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[key] != nil {
		return false
	}
	r := &resident{key: key, bytes: size, mark: storage.NewMark(md.LastRefUnix, md.Refs)}
	s.entries[key] = s.window.PushBack(r)
	s.windowBytes += size
	return true
}

// Reuse promotes an entry. Previously popular entries age out in recency order.
func (s *segments) Get(key object.IDHash) *storage.Mark {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil {
		return nil
	}
	r := e.Value.(*resident)
	if r.protected {
		s.protected.MoveToBack(e)
	} else if r.bytes <= s.protectedLimit {
		s.window.Remove(e)
		r.protected = true
		s.entries[key] = s.protected.PushBack(r)
		s.protectedBytes += r.bytes
		s.windowBytes -= r.bytes
		for s.protectedBytes > s.protectedLimit {
			oldest := s.protected.Remove(s.protected.Front()).(*resident)
			oldest.protected = false
			s.entries[oldest.key] = s.window.PushBack(oldest)
			s.protectedBytes -= oldest.bytes
			s.windowBytes += oldest.bytes
		}
	}
	return &r.mark
}

func (s *segments) Peek(key object.IDHash) *storage.Mark {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[key]; e != nil {
		return &e.Value.(*resident).mark
	}
	return nil
}

func (s *segments) Remove(key object.IDHash) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[key]
	if e == nil {
		return false
	}
	r := e.Value.(*resident)
	if r.protected {
		s.protected.Remove(e)
		s.protectedBytes -= r.bytes
	} else {
		s.window.Remove(e)
		s.windowBytes -= r.bytes
	}
	delete(s.entries, key)
	return true
}

func (s *segments) Len() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.entries) }
func (s *segments) overLimit() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.windowBytes > s.windowLimit
}

func (s *segments) LeastUsed(except object.IDHash) (object.IDHash, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range []*list.List[*resident]{&s.window, &s.protected} {
		for e := q.Front(); e != nil; e = e.Next() {
			if key := e.Value.(*resident).key; key != except {
				return key, true
			}
		}
	}
	return object.IDHash{}, false
}

func (s *segments) TopK(n int) []object.IDHash {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []object.IDHash
	for _, q := range []*list.List[*resident]{&s.protected, &s.window} {
		for e := q.Back(); e != nil && len(out) < n; e = e.Prev() {
			out = append(out, e.Value.(*resident).key)
		}
	}
	return out
}
