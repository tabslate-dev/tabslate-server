package ratelimit

import (
	"context"
	"sync"
	"time"
)

// staleWindowAge bounds how long a sliding-window entry may sit idle before
// the periodic sweep reclaims it. It must exceed every configured rate-limit
// window in this application so an active key is never evicted mid-use.
const staleWindowAge = time.Hour

type windowEntry struct {
	timestamps []int64 // UnixNano
	lastAccess int64   // UnixNano, updated on every Allow call
}

type counterEntry struct {
	count   int64
	resetAt int64 // UnixNano
}

// InMemoryLimiter is a process-local Limiter. For multi-instance deployments
// use RedisLimiter so rate-limit state is shared across instances.
type InMemoryLimiter struct {
	mu        sync.Mutex
	windows   map[string]*windowEntry
	counters  map[string]*counterEntry
	done      chan struct{}
	closeOnce sync.Once
}

func NewInMemoryLimiter() *InMemoryLimiter {
	l := &InMemoryLimiter{
		windows:  make(map[string]*windowEntry),
		counters: make(map[string]*counterEntry),
		done:     make(chan struct{}),
	}
	go l.sweep()
	return l
}

func (l *InMemoryLimiter) Allow(_ context.Context, key string, limit int, window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now().UnixNano()
	cutoff := now - window.Nanoseconds()

	e, ok := l.windows[key]
	if !ok {
		e = &windowEntry{}
		l.windows[key] = e
	}
	e.lastAccess = now

	// Drop timestamps outside the window.
	valid := e.timestamps[:0]
	for _, ts := range e.timestamps {
		if ts > cutoff {
			valid = append(valid, ts)
		}
	}
	e.timestamps = valid

	if len(e.timestamps) >= limit {
		return false
	}
	e.timestamps = append(e.timestamps, now)
	return true
}

func (l *InMemoryLimiter) IncrCounter(_ context.Context, key string, window time.Duration) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now().UnixNano()
	e, ok := l.counters[key]
	if !ok || now > e.resetAt {
		l.counters[key] = &counterEntry{count: 1, resetAt: now + window.Nanoseconds()}
		return 1, nil
	}
	e.count++
	return e.count, nil
}

func (l *InMemoryLimiter) ResetCounter(_ context.Context, key string) error {
	l.mu.Lock()
	delete(l.counters, key)
	l.mu.Unlock()
	return nil
}

func (l *InMemoryLimiter) GetCounter(_ context.Context, key string) (int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now().UnixNano()
	e, ok := l.counters[key]
	if !ok {
		return 0, nil
	}
	if now > e.resetAt {
		// Expired counters are never read again under normal use; reclaim
		// the entry now instead of waiting for the periodic sweep so that
		// attacker-generated keys (e.g. one per failed-login email) cannot
		// accumulate for the lifetime of the process.
		delete(l.counters, key)
		return 0, nil
	}
	return e.count, nil
}

// Close stops the background sweep goroutine.
func (l *InMemoryLimiter) Close() {
	l.closeOnce.Do(func() { close(l.done) })
}

func (l *InMemoryLimiter) sweep() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-l.done:
			return
		case <-ticker.C:
			now := time.Now().UnixNano()
			l.mu.Lock()
			for k, e := range l.counters {
				if now > e.resetAt {
					delete(l.counters, k)
				}
			}
			for k, e := range l.windows {
				if now-e.lastAccess > staleWindowAge.Nanoseconds() {
					delete(l.windows, k)
				}
			}
			l.mu.Unlock()
		}
	}
}
