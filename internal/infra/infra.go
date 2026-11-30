package infra

import (
	"context"
	"fmt"
	"log"

	"github.com/tabslate-dev/tabslate-server/internal/pubsub"
	"github.com/tabslate-dev/tabslate-server/internal/ratelimit"
	"github.com/tabslate-dev/tabslate-server/internal/store"
	"github.com/redis/go-redis/v9"
)

// Providers holds the three infrastructure providers wired by New.
type Providers struct {
	Hub     pubsub.Hub
	Cache   store.Cache
	Limiter ratelimit.Limiter
	rdb     *redis.Client
}

// Ping checks Redis connectivity. Returns nil when Redis is not configured (in-memory mode).
func (p *Providers) Ping(ctx context.Context) error {
	if p.rdb == nil {
		return nil
	}
	if err := p.rdb.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis ping: %w", err)
	}
	return nil
}

// New creates Providers from redisURL.
// If redisURL is empty all providers use in-memory implementations (OSS mode).
// The returned cleanup function must be called on process shutdown.
func New(redisURL string) (*Providers, func(), error) {
	if redisURL == "" {
		log.Println("infra: using in-memory providers (OSS mode)")
		hub := pubsub.NewInMemoryHub()
		cache := store.NewInMemoryCache()
		limiter := ratelimit.NewInMemoryLimiter()
		cleanup := func() { hub.Close(); cache.Close(); limiter.Close() }
		return &Providers{
			Hub:     hub,
			Cache:   cache,
			Limiter: limiter,
		}, cleanup, nil
	}

	opt, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse REDIS_URL: %w", err)
	}
	log.Printf("infra: using Redis providers (%s)", opt.Addr)
	rdb := redis.NewClient(opt)
	success := false
	defer func() {
		if !success {
			rdb.Close()
		}
	}()
	hub := pubsub.NewRedisHub(rdb)
	p := &Providers{
		Hub:     hub,
		Cache:   store.NewRedisCache(rdb),
		Limiter: ratelimit.NewRedisLimiter(rdb),
		rdb:     rdb,
	}
	success = true
	return p, func() { hub.Close(); rdb.Close() }, nil
}
