package limiter

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/logging"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/luautil"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/metrics"
	"github.com/redis/go-redis/v9"
)

//go:embed lua/token_bucket.lua
var luaScript string

// RedisAtomicTokenBucket is the production limiter path.
//
// Why Lua: a naive GET-then-SET from Go has a race — two sidecars can both read
// "1 token left" and both allow. EVAL runs refill + deduct atomically on the Redis primary.
type RedisAtomicTokenBucket struct {
	rdb        redis.UniversalClient
	capacity   int
	refillRate float64
	script     *redis.Script
}

// flatBucketKey is the Redis key of a flat /check token bucket. The "flat:"
// segment keeps it out of the hierarchical namespace (rate:global,
// rate:tenant:<t>, rate:user:<t>|<u>, rate:endpoint:<t>|<e>): user IDs may
// contain ':', so a bare "rate:<user>" let the user "global" or "tenant:acme"
// share, and drain, a hierarchical bucket.
func flatBucketKey(userID string) string {
	return "rate:flat:" + userID
}

func NewRedisAtomicTokenBucket(rdb redis.UniversalClient, capacity int, refillRate float64) *RedisAtomicTokenBucket {
	return &RedisAtomicTokenBucket{
		rdb:        rdb,
		capacity:   capacity,
		refillRate: refillRate,
		script:     redis.NewScript(luaScript),
	}
}

func (tb *RedisAtomicTokenBucket) Allow(ctx context.Context, userID string) (bool, int, error) {
	allowed, remaining, _, err := tb.AllowWithLimits(ctx, userID, tb.capacity, tb.refillRate)
	return allowed, remaining, err
}

// AllowWithLimits is Allow with this call's capacity and refill rate (a runtime
// override) instead of the configured ones; the Lua script already takes both
// per call. The token bucket has no measured wait, so retryAfter is always 0
// ("no hint").
func (tb *RedisAtomicTokenBucket) AllowWithLimits(ctx context.Context, userID string, capacity int, refillRate float64) (bool, int, time.Duration, error) {
	key := flatBucketKey(userID)
	now := time.Now().UnixMilli()

	start := time.Now()
	result, err := tb.script.Run(ctx, tb.rdb, []string{key},
		capacity,
		refillRate,
		now,
		1, // one request consumes one token
	).Result()
	metrics.RecordRedisDuration(time.Since(start).Seconds())

	if err != nil {
		logging.Error(ctx, "token bucket lua script failed",
			"component", "limiter",
			"operation", "redis_lua",
			"algorithm", "token_bucket",
			"error", err,
		)
		return false, 0, 0, err
	}

	values, ok := result.([]interface{})
	if !ok || len(values) < 2 {
		logging.Error(ctx, "token bucket lua returned unexpected result",
			"component", "limiter",
			"operation", "redis_lua",
			"algorithm", "token_bucket",
		)
		return false, 0, 0, fmt.Errorf("unexpected lua result")
	}

	allowed := luautil.LuaInt(values[0]) == 1
	remaining := int(luautil.LuaInt(values[1]))

	return allowed, remaining, 0, nil
}
