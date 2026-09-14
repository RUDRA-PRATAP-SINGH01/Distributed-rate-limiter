// Package main is the central rate limiter service.
//
// This process owns the authoritative quota state in Redis. Sidecars call it over HTTP;
// they may cache denials locally but never own the source of truth. That split keeps
// enforcement consistent across a fleet while still cutting latency on hot paths.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/audit"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/auth"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/circuitbreaker"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/limiter"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/logging"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/override"
	redisclient "github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/redis"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// hierarchicalAllowedOn returns an error if the configured Redis mode cannot support multi-key atomic EVAL.
func hierarchicalAllowedOn(mode redisclient.Mode) error {
	if mode == redisclient.ModeCluster {
		return errors.New("redis cluster mode is unsupported for hierarchical rate limiting; multi-key EVAL across global/tenant/user/endpoint keys requires a single primary or Sentinel failover; disable hierarchical limiting (ENABLE_HIERARCHICAL=false) or use standalone/Sentinel Redis")
	}
	return nil
}

var limiterInstance RateLimiter
var hierarchicalLimiter *limiter.HierarchicalLimiter
var overrideStore *override.Store
var redisCircuit *circuitbreaker.Breaker
var auditStore *audit.Store
var redisCfg redisclient.Config

func main() {
	logging.Init()
	cfg := LoadConfig()

	otelCfg := telemetry.LoadConfigFromEnv("rate-limiter")
	otelShutdown, err := telemetry.Init(context.Background(), otelCfg)
	if err != nil {
		logging.Fatal("OpenTelemetry init failed", "error", err)
	}

	redisCfg = redisclient.LoadConfigFromEnv()
	if err := redisCfg.Validate(); err != nil {
		logging.Fatal("Invalid Redis configuration", "error", err)
	}

	if cfg.EnableHierarchical {
		if err := hierarchicalAllowedOn(redisCfg.Mode); err != nil {
			logging.Fatal("Hierarchical rate limiter topology error", "error", err, "mode", redisCfg.Mode)
		}
	}

	// Fail fast if Redis is down. A limiter that starts without verified connectivity
	// would either panic on first request or silently mis-report health.
	rdb := redisclient.New(redisCfg)
	if err := redisclient.Ping(rdb); err != nil {
		logging.Fatal("Redis unreachable", "redis", redisclient.Describe(redisCfg), "error", err)
	}
	if otelCfg.Enabled {
		if err := telemetry.InstrumentRedis(rdb); err != nil {
			logging.Fatal("Redis OpenTelemetry instrumentation failed", "error", err)
		}
	}
	logging.Info(context.Background(), "Redis connection verified", "component", "limiter", "redis", redisclient.Describe(redisCfg))

	auditCfg := audit.LoadConfigFromEnv()
	auditStore = audit.NewStore(rdb, auditCfg)
	if auditCfg.Enabled {
		logging.Info(context.Background(), "Audit trail enabled",
			"component", "limiter",
			"retention", auditCfg.Retention.String(),
			"max_events", auditCfg.MaxEvents,
		)
	}

	cbCfg := circuitbreaker.LoadConfigFromEnv()
	// LocalStore: circuit state for Redis must not live in Redis. Otherwise the
	// breaker cannot open or fail-fast when Redis is down/slow (L-03 / H-04).
	redisCircuit = circuitbreaker.NewBreaker(circuitbreaker.NewLocalStore(cbCfg))
	logging.Info(context.Background(), "Redis circuit breaker enabled",
		"component", "limiter",
		"backend", "local",
		"failure_rate", cbCfg.FailureRateThreshold,
		"cooldown_ms", cbCfg.OpenCooldownMs,
	)

	// Override store sits beside the algorithm layer: limits can be tuned at runtime
	// without redeploying binaries. Lookups (including "no override") are cached
	// locally; a background poll of config:generation picks up other replicas'
	// writes, so a warm check makes no override round trip to Redis.
	overrideStore = override.NewStore(rdb, time.Duration(cfg.OverrideCacheTTLMs)*time.Millisecond)
	stopOverrideRefresh := overrideStore.StartGenerationRefresh(override.GenerationRefreshInterval)

	// Algorithm is swappable via env. Token bucket gives smooth refill; sliding window
	// gives hard per-window caps. Both use Lua so increment + read is atomic cluster-wide.
	switch cfg.Algorithm {
	case "sliding":
		limiterInstance = limiter.NewRedisSlidingWindow(rdb, cfg.Capacity, time.Duration(cfg.WindowSec)*time.Second)
		logging.Info(context.Background(), "Using Redis sliding window algorithm",
			"component", "limiter",
			"algorithm", "sliding_window",
			"capacity", cfg.Capacity,
			"window_sec", cfg.WindowSec,
		)
	case "token":
		fallthrough
	default:
		limiterInstance = limiter.NewRedisAtomicTokenBucket(rdb, cfg.Capacity, cfg.RefillRate)
		logging.Info(context.Background(), "Using Redis token bucket algorithm",
			"component", "limiter",
			"algorithm", "token_bucket",
		)
	}

	if cfg.EnableHierarchical {
		hierarchicalLimiter = limiter.NewHierarchicalLimiter(
			rdb,
			cfg.GlobalCapacity, cfg.TenantCapacity, cfg.UserCapacity, cfg.EndpointCapacity,
			cfg.GlobalRefillRate, cfg.TenantRefillRate, cfg.UserRefillRate, cfg.EndpointRefillRate,
		)
		logging.Info(context.Background(), "Hierarchical limiter enabled",
			"component", "limiter",
			"algorithm", "hierarchical",
		)
	}

	metricsKey := ""
	if cfg.MetricsRequireAuth {
		metricsKey = cfg.MetricsAuthKey()
	}
	mux := http.NewServeMux()

	// Metrics stay open by default so Prometheus can scrape without bearer tokens.
	// Flip METRICS_REQUIRE_AUTH in production if the endpoint is on a public network.
	mux.Handle("/metrics", auth.RequireAPIKey(metricsKey, promhttp.Handler().ServeHTTP))

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		h := redisclient.CheckHealth(r.Context(), rdb, redisCfg)
		if !h.Connected {
			logRedisHealthTransition(r.Context(), false, h.Error)
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "unhealthy",
				"redis":  h,
			})
			return
		}
		logRedisHealthTransition(r.Context(), true, "")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "healthy",
			"redis":  h,
		})
	})

	// /check is the flat per-user limiter path. Protected by INTERNAL_API_KEY so only
	// trusted sidecars (or internal services) can consume quota on behalf of users.
	mux.HandleFunc("/check", auth.RequireAPIKey(cfg.InternalAPIKey, checkHandler(cfg)))

	if cfg.EnableHierarchical {
		mux.HandleFunc("/check_hierarchical", auth.RequireAPIKey(cfg.InternalAPIKey, hierarchicalCheckHandler(cfg)))
	}

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      telemetry.WrapHandler(mux, otelCfg.ServiceName),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// Admin API runs on a separate port so override CRUD can be network-isolated from
	// the hot /check path in production (e.g. internal-only on Railway/K8s).
	adminSrv := startAdminServer(cfg, overrideStore, rdb, auditStore)

	go func() {
		logging.Info(context.Background(), "Server starting", "component", "limiter", "port", cfg.Port)
		var err error
		if cfg.TLSCertFile != "" {
			err = srv.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			logging.Fatal("listen failed", "error", err)
		}
	}()

	// Graceful shutdown drains in-flight checks before exit — important during rolling deploys.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	logging.Info(context.Background(), "Shutting down server", "component", "limiter")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if adminSrv != nil {
		if err := adminSrv.Shutdown(ctx); err != nil {
			logging.Error(ctx, "Admin server shutdown error", "component", "limiter", "error", err)
		}
	}
	if err := srv.Shutdown(ctx); err != nil {
		logging.Fatal("Server forced to shutdown", "error", err)
	}
	stopOverrideRefresh()
	if auditStore != nil && auditCfg.Enabled && auditCfg.Async {
		logging.Info(ctx, "Draining audit queue", "component", "limiter")
		if err := auditStore.Shutdown(ctx); err != nil {
			logging.Error(ctx, "Audit shutdown incomplete", "component", "limiter", "error", err)
		}
	}
	if err := otelShutdown(ctx); err != nil {
		logging.Error(ctx, "OpenTelemetry shutdown error", "component", "limiter", "error", err)
	}
	if auditStore != nil && !auditStore.RedisCloseSafe() {
		logging.Warn(ctx, "Skipping Redis close while audit workers are still active",
			"component", "limiter",
		)
	} else if err := redisclient.Close(rdb); err != nil {
		logging.Error(ctx, "Redis close error", "component", "limiter", "error", err)
	} else {
		logging.Info(ctx, "Redis client closed", "component", "limiter")
	}
	logging.Info(context.Background(), "Server exited", "component", "limiter")
}
