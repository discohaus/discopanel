package proxy

import (
	"strings"
	"sync"
	"time"
)

// Default TTL for pending player transfer intents
const defaultIntentTTL = 2 * time.Minute

// Pending server transfer for a reconnecting player
type transferIntent struct {
	serverID string
	expires  time.Time
}

// Stores pending player transfers keyed by lowercase name
type IntentTable struct {
	mu sync.Mutex
	m  map[string]transferIntent
}

func NewIntentTable() *IntentTable {
	return &IntentTable{m: make(map[string]transferIntent)}
}

// Stores target server ID for a player's next join
func (t *IntentTable) Put(player, serverID string, ttl time.Duration) {
	if player == "" || serverID == "" {
		return
	}
	if ttl <= 0 {
		ttl = defaultIntentTTL
	}
	t.mu.Lock()
	t.sweepLocked()
	t.m[strings.ToLower(player)] = transferIntent{
		serverID: serverID,
		expires:  time.Now().Add(ttl),
	}
	t.mu.Unlock()
}

// Consumes and returns a player's pending target server
func (t *IntentTable) Claim(player string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked()
	key := strings.ToLower(player)
	intent, ok := t.m[key]
	if !ok {
		return "", false
	}
	delete(t.m, key)
	return intent.serverID, true
}

// Removes expired intents while caller holds mutex
func (t *IntentTable) sweepLocked() {
	now := time.Now()
	for key, intent := range t.m {
		if now.After(intent.expires) {
			delete(t.m, key)
		}
	}
}
