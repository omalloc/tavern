package lifecycle

import "sync"

// Gate drains active operations before closing a database held by multiple callers.
type Gate struct {
	mu     sync.RWMutex
	closed bool
}

func (g *Gate) Begin() bool {
	// Iterator callbacks may reenter the DB while Close is waiting.
	if !g.mu.TryRLock() {
		return false
	}
	if g.closed {
		g.mu.RUnlock()
		return false
	}
	return true
}

func (g *Gate) End() { g.mu.RUnlock() }

func (g *Gate) Close(closeDB func() error) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil
	}
	g.closed = true
	return closeDB()
}
