// Package override holds runtime limit overrides stored in Redis with a
// generation-validated local cache.
//
// A monotonic Redis generation counter (config:generation) increments on every
// write/delete. Each replica polls it in the background (StartGenerationRefresh,
// every GenerationRefreshInterval) and drops its cache when it moves, so the
// check path reads overrides, including "no override", from memory with no
// Redis round trip. A write on this replica invalidates its own cache at once;
// other replicas see it within one refresh interval, without Pub/Sub
// missed-message risk.
package override

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/metrics"
	"github.com/redis/go-redis/v9"
)

const generationKey = "config:generation"

// GenerationRefreshInterval is how often StartGenerationRefresh polls
// config:generation. It bounds how long another replica's admin write can stay
// invisible here while Redis is reachable.
const GenerationRefreshInterval = time.Second

type Config struct {
	Capacity   int     `json:"capacity"`
	RefillRate float64 `json:"refill_rate,omitempty"`
}

type Store struct {
	rdb   redis.UniversalClient
	cache sync.Map // keyed by full Redis key; safe for concurrent readers
	ttl   time.Duration

	localGeneration atomic.Int64
}

// cachedEntry caches one lookup, including a miss (found=false), so levels
// without an override cost no Redis round trip either. gen is the generation
// the lookup started under; an entry from an older generation is ignored.
type cachedEntry struct {
	cfg    Config
	found  bool
	gen    int64
	expiry time.Time
}

func NewStore(rdb redis.UniversalClient, ttl time.Duration) *Store {
	return &Store{rdb: rdb, ttl: ttl}
}

func (s *Store) key(level, id string) string {
	return fmt.Sprintf("config:%s:%s", level, id)
}

func (s *Store) GetGlobalOverride(ctx context.Context) (Config, bool) {
	return s.getOverride(ctx, "global", "default")
}

func (s *Store) GetUserOverride(ctx context.Context, tenantID, userID string) (Config, bool) {
	return s.getOverride(ctx, "user", UserOverrideID(tenantID, userID))
}

func (s *Store) GetTenantOverride(ctx context.Context, tenantID string) (Config, bool) {
	return s.getOverride(ctx, "tenant", tenantID)
}

func (s *Store) GetEndpointOverride(ctx context.Context, tenantID, endpoint string) (Config, bool) {
	return s.getOverride(ctx, "endpoint", EndpointOverrideID(tenantID, endpoint))
}

// UserOverrideID scopes user limits per tenant, like the user bucket
// rate:user:<tenant>|<user>: an override for one tenant's alice never changes
// another tenant's alice. The first '|' ends the tenant, which cannot contain
// one; the user ID may.
func UserOverrideID(tenantID, userID string) string {
	return tenantID + "|" + userID
}

// EndpointOverrideID scopes endpoint limits per tenant — two tenants can share a path
// like /api/login without sharing the same bucket.
func EndpointOverrideID(tenantID, endpoint string) string {
	return tenantID + "|" + endpoint
}

// StartGenerationRefresh polls config:generation every interval until the
// returned stop func is called (stop waits for the poller to exit).
func (s *Store) StartGenerationRefresh(interval time.Duration) (stop func()) {
	t := time.NewTicker(interval)
	stopLoop := s.startRefreshLoop(t.C)
	return func() {
		stopLoop()
		t.Stop()
	}
}

// startRefreshLoop refreshes once immediately, then on every tick.
func (s *Store) startRefreshLoop(tick <-chan time.Time) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.refreshTick(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick:
				s.refreshTick(ctx)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// refreshTick picks up other replicas' writes and drops expired entries, so
// cached misses for IDs that are no longer seen do not accumulate.
func (s *Store) refreshTick(ctx context.Context) {
	s.RefreshGeneration(ctx)
	now := time.Now()
	s.cache.Range(func(k, v any) bool {
		if !now.Before(v.(*cachedEntry).expiry) {
			s.cache.Delete(k)
		}
		return true
	})
}

// RefreshGeneration clears the local cache when Redis reports a newer generation.
// On a Redis error the cache is kept; entries still expire after the TTL.
func (s *Store) RefreshGeneration(ctx context.Context) {
	gen, err := s.rdb.Get(ctx, generationKey).Int64()
	if errors.Is(err, redis.Nil) {
		gen = 0
	} else if err != nil {
		metrics.RecordOverrideGenerationRefreshError()
		return
	}
	metrics.RecordOverrideGeneration(float64(gen))
	if gen == s.localGeneration.Load() {
		return
	}
	s.localGeneration.Store(gen)
	s.cache.Range(func(k, _ any) bool {
		s.cache.Delete(k)
		return true
	})
	metrics.RecordOverrideCacheInvalidation()
}

// getOverride loads an override level from cache or Redis. Both hits and
// misses are cached until the TTL or the next generation change.
// On cache miss with a cancelled context or Redis timeout/error, it returns
// (Config{}, false) without caching, so the caller safely falls back to
// static defaults (M-02) and retries Redis on the next lookup.
func (s *Store) getOverride(ctx context.Context, level, id string) (Config, bool) {
	key := s.key(level, id)
	gen := s.localGeneration.Load()

	if val, ok := s.cache.Load(key); ok {
		entry := val.(*cachedEntry)
		if entry.gen == gen && time.Now().Before(entry.expiry) {
			return entry.cfg, entry.found
		}
	}

	data, err := s.rdb.HGetAll(ctx, key).Result()
	if err != nil {
		return Config{}, false
	}

	entry := &cachedEntry{found: len(data) > 0, gen: gen, expiry: time.Now().Add(s.ttl)}
	if entry.found {
		capacity, _ := strconv.Atoi(data["capacity"])
		rate, _ := strconv.ParseFloat(data["refill_rate"], 64)
		entry.cfg = Config{Capacity: capacity, RefillRate: rate}
	}
	s.cache.Store(key, entry)
	return entry.cfg, entry.found
}

func (s *Store) SetOverride(ctx context.Context, level, id string, cfg Config) error {
	key := s.key(level, id)
	pipe := s.rdb.Pipeline()
	pipe.HSet(ctx, key, "capacity", cfg.Capacity, "refill_rate", cfg.RefillRate)
	incr := pipe.Incr(ctx, generationKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	gen, _ := incr.Result()
	s.localGeneration.Store(gen)
	s.cache.Delete(key)
	metrics.RecordOverrideGeneration(float64(gen))
	return nil
}

func (s *Store) DeleteOverride(ctx context.Context, level, id string) error {
	key := s.key(level, id)
	pipe := s.rdb.Pipeline()
	pipe.Del(ctx, key)
	incr := pipe.Incr(ctx, generationKey)
	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}
	gen, _ := incr.Result()
	s.localGeneration.Store(gen)
	s.cache.Delete(key)
	metrics.RecordOverrideGeneration(float64(gen))
	return nil
}
