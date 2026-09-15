package idempotency

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/luautil"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/metrics"
	redisclient "github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/redis"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/telemetry"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
)

//go:embed lua/claim.lua
var claimLua string

//go:embed lua/complete.lua
var completeLua string

//go:embed lua/fail.lua
var failLua string

//go:embed lua/release.lua
var releaseLua string

// RedisStore is the production idempotency backend.
type RedisStore struct {
	rdb            redis.UniversalClient
	cfg            Config
	claimScript    *redis.Script
	completeScript *redis.Script
	failScript     *redis.Script
	releaseScript  *redis.Script
}

func NewRedisStore(rdb redis.UniversalClient, cfg Config) *RedisStore {
	return &RedisStore{
		rdb:            rdb,
		cfg:            cfg,
		claimScript:    redis.NewScript(claimLua),
		completeScript: redis.NewScript(completeLua),
		failScript:     redis.NewScript(failLua),
		releaseScript:  redis.NewScript(releaseLua),
	}
}

func metaKey(scope, key string) string {
	tag := redisclient.SanitizeHashTag(scope)
	return fmt.Sprintf("idem:{%s}:meta:%s", tag, key)
}

func bodyKey(scope, key string) string {
	tag := redisclient.SanitizeHashTag(scope)
	return fmt.Sprintf("idem:{%s}:body:%s", tag, key)
}

func evalKeys(scope, key string) []string {
	return []string{metaKey(scope, key), bodyKey(scope, key)}
}

func (s *RedisStore) Claim(ctx context.Context, scope, key, requestHash string) (*ClaimResponse, error) {
	if err := ValidateKey(key); err != nil {
		return nil, err
	}

	ctx, span := telemetry.StartSpan(ctx, "idempotency.claim")
	defer span.End()

	start := time.Now()
	fenceToken := uuid.New().String()
	result, err := s.claimScript.Run(ctx, s.rdb,
		evalKeys(scope, key),
		requestHash,
		NowMillis(),
		s.cfg.LockTTL,
		s.cfg.CompletedTTL,
		fenceToken,
	).Result()
	metrics.RecordIdempotencyRedisDuration(time.Since(start).Seconds())

	if err != nil {
		metrics.RecordIdempotencyClaim("error")
		telemetry.RecordError(span, err)
		return nil, fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}

	values, ok := result.([]interface{})
	if !ok || len(values) < 1 {
		metrics.RecordIdempotencyClaim("error")
		err := fmt.Errorf("%w: unexpected lua result", ErrStoreUnavailable)
		telemetry.RecordError(span, err)
		return nil, err
	}

	code := luautil.LuaInt(values[0])
	switch code {
	case 1:
		metrics.RecordIdempotencyClaim("claimed")
		token := fenceToken
		if len(values) > 1 {
			token = luautil.LuaString(values[1])
		}
		return &ClaimResponse{Result: ResultClaimed, FenceToken: token}, nil
	case 2:
		metrics.RecordIdempotencyClaim("replay")
		status := int(luautil.LuaInt(values[1]))
		headers := decodeHeaders(luautil.LuaString(values[2]))
		body := []byte(luautil.LuaString(values[3]))
		return &ClaimResponse{
			Result:      ResultReplay,
			HTTPStatus:  status,
			Headers:     headers,
			Body:        body,
			BodyOmitted: len(values) > 4 && luautil.LuaInt(values[4]) == 1,
		}, nil
	case 3:
		metrics.RecordIdempotencyClaim("in_progress")
		retryMs := int64(0)
		if len(values) > 1 {
			retryMs = luautil.LuaInt(values[1])
		}
		return &ClaimResponse{Result: ResultInProgress, RetryAfterMs: retryMs}, nil
	case 0:
		metrics.RecordIdempotencyClaim("hash_mismatch")
		return &ClaimResponse{Result: ResultHashMismatch}, nil
	default:
		metrics.RecordIdempotencyClaim("error")
		err := fmt.Errorf("%w: unknown claim code %d", ErrStoreUnavailable, code)
		telemetry.RecordError(span, err)
		return nil, err
	}
}

// Complete stores the upstream response for replay. A body over MaxBodyBytes is
// not stored, but the record still completes (status + headers, body omitted):
// the upstream has already run, so the key must not become claimable again.
func (s *RedisStore) Complete(ctx context.Context, req CompleteRequest) error {
	body, omitted := s.storableBody(req.Body, req.BodyOmitted)

	ctx, span := telemetry.StartSpan(ctx, "idempotency.complete",
		attribute.Int("http.status_code", req.HTTPStatus),
		attribute.Bool("idempotency.body_omitted", omitted),
	)
	defer span.End()

	start := time.Now()
	result, err := s.completeScript.Run(ctx, s.rdb,
		evalKeys(req.Scope, req.Key),
		req.HTTPStatus,
		encodeHeaders(req.Headers),
		string(body),
		s.cfg.CompletedTTL,
		NowMillis(),
		s.cfg.InlineThreshold,
		req.FenceToken,
		luaFlag(omitted),
	).Result()
	metrics.RecordIdempotencyRedisDuration(time.Since(start).Seconds())

	if err != nil {
		telemetry.RecordError(span, err)
		return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}

	values, ok := result.([]interface{})
	if !ok || len(values) < 1 || luautil.LuaInt(values[0]) != 1 {
		telemetry.RecordError(span, ErrStaleFence)
		return ErrStaleFence
	}

	metrics.RecordIdempotencyComplete()
	return nil
}

// Fail marks the record failed (replayed until LockTTL, then claimable). A body
// over MaxBodyBytes is omitted as in Complete.
func (s *RedisStore) Fail(ctx context.Context, req FailRequest) error {
	body, omitted := s.storableBody(req.Body, req.BodyOmitted)

	ctx, span := telemetry.StartSpan(ctx, "idempotency.fail",
		attribute.Int("http.status_code", req.HTTPStatus),
		attribute.Bool("idempotency.body_omitted", omitted),
	)
	defer span.End()

	start := time.Now()
	result, err := s.failScript.Run(ctx, s.rdb,
		[]string{metaKey(req.Scope, req.Key)},
		req.HTTPStatus,
		encodeHeaders(req.Headers),
		string(body),
		s.cfg.LockTTL,
		NowMillis(),
		req.FenceToken,
		luaFlag(omitted),
	).Result()
	metrics.RecordIdempotencyRedisDuration(time.Since(start).Seconds())

	if err != nil {
		telemetry.RecordError(span, err)
		return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}

	values, ok := result.([]interface{})
	if !ok || len(values) < 1 || luautil.LuaInt(values[0]) != 1 {
		telemetry.RecordError(span, ErrStaleFence)
		return ErrStaleFence
	}

	metrics.RecordIdempotencyClaim("failed")
	return nil
}

// Release deletes a record still in processing under req's fence, so the next
// request with the key claims it again. It is for requests rejected before the
// upstream ran (rate-limited, limiter unavailable): unlike Fail it leaves no
// stored response to replay. A fence that no longer matches (the lease expired
// and another request owns the key) deletes nothing and returns ErrStaleFence.
func (s *RedisStore) Release(ctx context.Context, req ReleaseRequest) error {
	ctx, span := telemetry.StartSpan(ctx, "idempotency.release")
	defer span.End()

	start := time.Now()
	result, err := s.releaseScript.Run(ctx, s.rdb,
		[]string{metaKey(req.Scope, req.Key)},
		req.FenceToken,
	).Result()
	metrics.RecordIdempotencyRedisDuration(time.Since(start).Seconds())

	if err != nil {
		telemetry.RecordError(span, err)
		return fmt.Errorf("%w: %w", ErrStoreUnavailable, err)
	}

	values, ok := result.([]interface{})
	if !ok || len(values) < 1 || luautil.LuaInt(values[0]) != 1 {
		telemetry.RecordError(span, ErrStaleFence)
		return ErrStaleFence
	}

	metrics.RecordIdempotencyClaim("released")
	return nil
}

// storableBody returns the body to persist and whether it is omitted, either
// because the caller already dropped it or because it exceeds MaxBodyBytes.
func (s *RedisStore) storableBody(body []byte, omitted bool) ([]byte, bool) {
	if omitted || int64(len(body)) > s.cfg.MaxBodyBytes {
		return nil, true
	}
	return body, false
}

func luaFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// ReadBody reads and restores the request body for fingerprinting and proxying.
func ReadBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer func() { _ = r.Body.Close() }()
	limited := io.LimitReader(r.Body, maxBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, ErrBodyTooLarge
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}
