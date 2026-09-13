package pubsub

// Hub is a pub/sub broadcaster for SSE connections.
// Implementations must be safe for concurrent use.
type Hub interface {
	// TrySubscribe atomically enforces the per-instance connection limit and
	// returns a receive-only channel that receives new seq values.
	TrySubscribe(userID string, limit int) (connID int64, ch <-chan int64, ok bool)
	Broadcast(userID string, seq int64)
	Unsubscribe(userID string, connID int64)
}
