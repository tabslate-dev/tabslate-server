package pubsub

import (
	"sync"
	"sync/atomic"
)

// InMemoryHub is a process-local Hub implementation. Safe for single-instance
// deployments. For multi-instance use RedisHub.
type InMemoryHub struct {
	mu   sync.RWMutex
	subs map[string]map[int64]chan int64
	next atomic.Int64
}

func NewInMemoryHub() *InMemoryHub {
	return &InMemoryHub{subs: make(map[string]map[int64]chan int64)}
}

func (h *InMemoryHub) Subscribe(userID string) (int64, <-chan int64) {
	h.mu.Lock()
	connID, ch := h.subscribeLocked(userID)
	h.mu.Unlock()
	return connID, ch
}

// TrySubscribe atomically enforces a connection limit for a user on this
// instance. Multi-instance deployments still enforce this limit per process.
func (h *InMemoryHub) TrySubscribe(userID string, limit int) (int64, <-chan int64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs[userID]) >= limit {
		return 0, nil, false
	}
	connID, ch := h.subscribeLocked(userID)
	return connID, ch, true
}

func (h *InMemoryHub) subscribeLocked(userID string) (int64, chan int64) {
	connID := h.next.Add(1)
	ch := make(chan int64, 8)
	if h.subs[userID] == nil {
		h.subs[userID] = make(map[int64]chan int64)
	}
	h.subs[userID][connID] = ch
	return connID, ch
}

func (h *InMemoryHub) Unsubscribe(userID string, connID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if conns, ok := h.subs[userID]; ok {
		if ch, ok := conns[connID]; ok {
			close(ch)
			delete(conns, connID)
		}
		if len(conns) == 0 {
			delete(h.subs, userID)
		}
	}
}

// Count returns the number of connections currently subscribed for userID.
func (h *InMemoryHub) Count(userID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs[userID])
}

func (h *InMemoryHub) Broadcast(userID string, seq int64) {
	h.mu.RLock()
	conns := h.subs[userID]
	snapshot := make([]chan int64, 0, len(conns))
	for _, ch := range conns {
		snapshot = append(snapshot, ch)
	}
	h.mu.RUnlock()
	for _, ch := range snapshot {
		select {
		case ch <- seq:
		default: // slow consumer: drop rather than stall other subscribers
		}
	}
}

// Close shuts down the hub, closing all subscriber channels.
func (h *InMemoryHub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, conns := range h.subs {
		for _, ch := range conns {
			close(ch)
		}
	}
	h.subs = make(map[string]map[int64]chan int64)
}
