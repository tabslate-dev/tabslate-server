package pubsub

// Hub is a pub/sub broadcaster for SSE connections.
// Subscribe returns a receive-only channel that receives new seq values.
// Implementations must be safe for concurrent use.
type Hub interface {
	Subscribe(userID string) (connID int64, ch <-chan int64)
	Broadcast(userID string, seq int64)
	Unsubscribe(userID string, connID int64)
	// Count returns the number of connections currently subscribed for
	// userID on this instance. In a multi-instance (RedisHub) deployment
	// this is a per-instance count, not a global one.
	Count(userID string) int
}
