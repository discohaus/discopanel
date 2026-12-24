package proxy

import (
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Max unmatched requests retained for diagnostics
const edgeMissCap = 64

// Synthetic probe hostname excluded from traffic counters
const ProbeHostname = "discopanel-probe.invalid"

// Unmatched request recorded for proxy diagnostics
type EdgeMiss struct {
	At       time.Time
	Lane     string
	Hostname string
	Remote   string
}

// Tracks proxy traffic counters and recent route misses
type EdgeObserver struct {
	httpTotal     atomic.Int64
	httpForwarded atomic.Int64
	httpHostIP    atomic.Int64
	mcTotal       atomic.Int64
	mcHostIP      atomic.Int64

	mu     sync.Mutex
	misses []EdgeMiss
	next   int
}

// Snapshot of proxy traffic counters and recent misses
type EdgeSnapshot struct {
	HTTPTotal     int64
	HTTPForwarded int64
	HTTPHostIP    int64
	MCTotal       int64
	MCHostIP      int64
	Misses        []EdgeMiss
}

func NewEdgeObserver() *EdgeObserver {
	return &EdgeObserver{misses: make([]EdgeMiss, 0, edgeMissCap)}
}

// Records an HTTP request and whether it matched
func (o *EdgeObserver) noteHTTP(hostname string, forwarded, matched bool, remote string) {
	if o == nil || hostname == ProbeHostname {
		return
	}
	o.httpTotal.Add(1)
	if forwarded {
		o.httpForwarded.Add(1)
	}
	if net.ParseIP(hostname) != nil {
		o.httpHostIP.Add(1)
	}
	if !matched {
		o.miss("http", hostname, remote)
	}
}

// Records a Minecraft handshake and whether it matched
func (o *EdgeObserver) noteMC(hostname string, matched bool, remote string) {
	if o == nil || hostname == ProbeHostname {
		return
	}
	o.mcTotal.Add(1)
	if net.ParseIP(hostname) != nil {
		o.mcHostIP.Add(1)
	}
	if !matched {
		o.miss("minecraft", hostname, remote)
	}
}

// Appends a route miss to the bounded ring buffer
func (o *EdgeObserver) miss(lane, hostname, remote string) {
	entry := EdgeMiss{At: time.Now(), Lane: lane, Hostname: hostname, Remote: remote}
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.misses) < edgeMissCap {
		o.misses = append(o.misses, entry)
		return
	}
	o.misses[o.next] = entry
	o.next = (o.next + 1) % edgeMissCap
}

// Returns traffic counters and recent misses newest first
func (o *EdgeObserver) Snapshot() EdgeSnapshot {
	if o == nil {
		return EdgeSnapshot{}
	}
	snap := EdgeSnapshot{
		HTTPTotal:     o.httpTotal.Load(),
		HTTPForwarded: o.httpForwarded.Load(),
		HTTPHostIP:    o.httpHostIP.Load(),
		MCTotal:       o.mcTotal.Load(),
		MCHostIP:      o.mcHostIP.Load(),
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	n := len(o.misses)
	snap.Misses = make([]EdgeMiss, 0, n)
	for i := 1; i <= n; i++ {
		idx := (o.next - i + n) % n
		if n < edgeMissCap {
			idx = n - i
		}
		snap.Misses = append(snap.Misses, o.misses[idx])
	}
	return snap
}

// Returns current proxy traffic diagnostics snapshot
func (m *Manager) EdgeSnapshot() EdgeSnapshot {
	return m.edge.Snapshot()
}

// Returns active TCP listener ports and running states
func (m *Manager) SocketStates() map[int]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[int]bool, len(m.tcpSockets))
	for port, sock := range m.tcpSockets {
		out[port] = sock.IsRunning()
	}
	return out
}
