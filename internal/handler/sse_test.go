package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TabSlate-dev/TabSlate-server/internal/store"
	"github.com/gin-gonic/gin"
)

func TestSSETokenIsConsumedAtomically(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cache := newConcurrentSSECache("user-1")
	hub := &sseTestHub{}
	h := NewSSEHandler(hub, cache)

	responses := make(chan int, 2)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/sync/stream?token=single-use", nil)
			h.Stream(c)
			responses <- w.Code
		}()
	}

	statuses := []int{<-responses, <-responses}
	if got := hub.subscriptions.Load(); got != 1 {
		t.Fatalf("subscriptions = %d, want 1", got)
	}
	if (statuses[0] == http.StatusOK) == (statuses[1] == http.StatusOK) {
		t.Fatalf("statuses = %v, want exactly one %d", statuses, http.StatusOK)
	}
}

type sseTestHub struct {
	subscriptions atomic.Int32
}

func (h *sseTestHub) TrySubscribe(_ string, _ int) (int64, <-chan int64, bool) {
	h.subscriptions.Add(1)
	ch := make(chan int64)
	close(ch)
	return 1, ch, true
}

func (h *sseTestHub) Broadcast(_ string, _ int64) {}

func (h *sseTestHub) Unsubscribe(_ string, _ int64) {}

type concurrentSSECache struct {
	mu       sync.Mutex
	value    []byte
	present  bool
	reads    int
	released chan struct{}
}

func newConcurrentSSECache(userID string) *concurrentSSECache {
	return &concurrentSSECache{
		value:    []byte(userID),
		present:  true,
		released: make(chan struct{}),
	}
}

func (c *concurrentSSECache) Set(_ context.Context, _ string, val []byte, _ time.Duration) error {
	c.mu.Lock()
	c.value = val
	c.present = true
	c.mu.Unlock()
	return nil
}

func (c *concurrentSSECache) Get(_ context.Context, _ string) ([]byte, bool, error) {
	c.mu.Lock()
	if !c.present {
		c.mu.Unlock()
		return nil, false, nil
	}
	c.reads++
	if c.reads == 2 {
		close(c.released)
	}
	c.mu.Unlock()
	<-c.released
	return c.value, true, nil
}

func (c *concurrentSSECache) Take(_ context.Context, _ string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.present {
		return nil, false, nil
	}
	c.present = false
	return c.value, true, nil
}

func (c *concurrentSSECache) Del(_ context.Context, _ string) error {
	c.mu.Lock()
	c.present = false
	c.mu.Unlock()
	return nil
}

var _ store.Cache = (*concurrentSSECache)(nil)
