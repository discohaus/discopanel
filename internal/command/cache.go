package command

import (
	"sync"

	"github.com/discohaus/discopanel/pkg/mcconsole"
)

type serverLock struct {
	mu   sync.Mutex
	refs int
}

// Holds one completion engine per server
type EngineCache struct {
	mu      sync.Mutex
	engines map[string]mcconsole.CompletionEngine
	locks   map[string]*serverLock
}

func NewEngineCache() *EngineCache {
	return &EngineCache{
		engines: make(map[string]mcconsole.CompletionEngine),
		locks:   make(map[string]*serverLock),
	}
}

// Serializes completion engine access per server
func (c *EngineCache) Lock(serverID string) func() {
	c.mu.Lock()
	entry, ok := c.locks[serverID]
	if !ok {
		entry = &serverLock{}
		c.locks[serverID] = entry
	}
	entry.refs++
	c.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		c.mu.Lock()
		entry.refs--
		if entry.refs == 0 && c.locks[serverID] == entry {
			delete(c.locks, serverID)
		}
		c.mu.Unlock()
	}
}

func (c *EngineCache) GetEngine(serverID string) (mcconsole.CompletionEngine, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	engine, ok := c.engines[serverID]
	return engine, ok
}

func (c *EngineCache) SetEngine(serverID string, engine mcconsole.CompletionEngine) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.engines[serverID] = engine
}

// Removes cached engine under the per-server lock
func (c *EngineCache) RemoveEngine(serverID string) {
	defer c.Lock(serverID)()
	c.mu.Lock()
	delete(c.engines, serverID)
	c.mu.Unlock()
}
