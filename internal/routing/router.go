package routing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/circuitbreaker"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/logging"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/metrics"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

const (
	HeaderGatewayID       = "X-Gateway-ID"
	HeaderGatewayScore    = "X-Gateway-Score"
	HeaderGatewayFailover = "X-Gateway-Failover"
)

// ErrResponseCopy is returned by Forward when the upstream answered but its
// response could not be copied to the client in full (upstream reset or client
// gone mid-body). The status line is already sent, so callers must not write
// an error response; they abort the client connection instead.
var ErrResponseCopy = errors.New("copy upstream response")

// Router performs intelligent gateway selection with failover.
type Router struct {
	store    *RedisStore
	selector *Selector
	client   *http.Client
	cfg      Config
	breaker  *circuitbreaker.Breaker
}

func NewRouter(store *RedisStore, client *http.Client, cfg Config, breaker *circuitbreaker.Breaker) *Router {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	client = GuardHTTPClient(client, cfg.AllowPrivate)
	return &Router{
		store:    store,
		selector: NewSelector(cfg),
		client:   client,
		cfg:      cfg,
		breaker:  breaker,
	}
}

// Seed registers gateways from static config on startup.
func (r *Router) Seed(ctx context.Context, gateways []Gateway) error {
	for _, gw := range gateways {
		if err := r.store.RegisterGateway(ctx, gw); err != nil {
			return err
		}
	}
	return nil
}

// StartHealthProbes runs background /health checks on all gateways.
func (r *Router) StartHealthProbes(ctx context.Context) {
	if r.cfg.ProbeIntervalSec <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(time.Duration(r.cfg.ProbeIntervalSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.probeAll(ctx)
			}
		}
	}()
}

func (r *Router) probeAll(ctx context.Context) {
	states, err := r.store.ListGateways(ctx)
	if err != nil {
		logging.Error(ctx, "routing gateway probe list failed",
			"component", "routing",
			"operation", "health_probe",
			"error", err,
		)
		return
	}
	for _, st := range states {
		if err := ValidateGatewayURL(st.URL, r.cfg.AllowPrivate); err != nil {
			logging.Error(ctx, "routing gateway probe skipped unsafe url",
				"component", "routing",
				"operation", "health_probe",
				"gateway_id", st.ID,
				"error", err,
			)
			continue
		}
		start := time.Now()
		probeURL := strings.TrimRight(st.URL, "/") + "/health"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			continue
		}
		resp, err := r.client.Do(req)
		latency := time.Since(start)
		success := err == nil && resp != nil && resp.StatusCode < 500
		if resp != nil {
			// Drain so the connection returns to the pool; probe payloads are
			// irrelevant, so read failures do not change the health verdict.
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		_ = r.store.UpdateHealthProbe(ctx, st.ID, success, latency)
	}
}

// Forward proxies the request to the best gateway with automatic failover.
func (r *Router) Forward(ctx context.Context, w http.ResponseWriter, req *http.Request, body []byte) error {
	ctx, span := telemetry.StartSpan(ctx, "sidecar.intelligent_route")
	defer span.End()

	states, err := r.store.ListGateways(ctx)
	if err != nil {
		telemetry.RecordError(span, err)
		return err
	}
	if len(states) == 0 {
		return fmt.Errorf("no gateways configured")
	}

	primary, ok := r.selector.PickPrimary(states)
	if !ok {
		return fmt.Errorf("no healthy gateways available")
	}

	metrics.RecordRoutingDecision(primary.State.ID, false)

	tried := []ScoredGateway{primary}
	tried = append(tried, r.selector.FailoverOrder(states, primary.State.ID)...)

	var lastErr error
	failover := false
	for i, candidate := range tried {
		if i > 0 {
			failover = true
			metrics.RecordRoutingFailover(candidate.State.ID)
		}

		if r.breaker != nil {
			allow, err := r.breaker.Allow(ctx, candidate.State.ID)
			if err != nil {
				lastErr = err
				continue
			}
			if !allow.Allowed {
				lastErr = fmt.Errorf("circuit %s for gateway %s", allow.State, candidate.State.ID)
				continue
			}
		}

		start := time.Now()
		resp, err := r.execute(ctx, req, body, candidate.State)
		latency := time.Since(start)
		success := err == nil && resp != nil && resp.StatusCode < 500
		timeout := false
		if r.breaker != nil {
			latencyThreshold := r.breaker.Config().LatencyThresholdMs
			timeout = circuitbreaker.ClassifyHTTP(err, statusCodeOrZero(resp), latency, latencyThreshold).Kind == circuitbreaker.OutcomeTimeout
		}

		_ = r.store.RecordOutcome(ctx, Outcome{
			GatewayID: candidate.State.ID,
			Latency:   latency,
			Success:   success,
			Timeout:   timeout,
		})

		if !success {
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err != nil {
				lastErr = err
			} else {
				lastErr = fmt.Errorf("gateway %s returned %d", candidate.State.ID, resp.StatusCode)
			}
			continue
		}

		w.Header().Set(HeaderGatewayID, candidate.State.ID)
		w.Header().Set(HeaderGatewayScore, fmt.Sprintf("%.2f", candidate.Score))
		if failover {
			w.Header().Set(HeaderGatewayFailover, "true")
		}
		span.SetAttributes(
			attribute.String("gateway.id", candidate.State.ID),
			attribute.Float64("gateway.score", candidate.Score),
			attribute.Bool("gateway.failover", failover),
		)
		copyErr := copyResponse(w, resp)
		_ = resp.Body.Close()
		if copyErr != nil {
			telemetry.RecordError(span, copyErr)
			return fmt.Errorf("%w: %w", ErrResponseCopy, copyErr)
		}
		return nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("all gateways failed")
	}
	telemetry.RecordError(span, lastErr)
	return lastErr
}

func (r *Router) execute(ctx context.Context, original *http.Request, body []byte, gw GatewayState) (*http.Response, error) {
	if err := ValidateGatewayURL(gw.URL, r.cfg.AllowPrivate); err != nil {
		return nil, err
	}
	target, err := url.Parse(gw.URL)
	if err != nil {
		return nil, err
	}
	path := original.URL.Path
	if path == "" {
		path = "/"
	}
	fullURL := strings.TrimRight(gw.URL, "/") + path
	if original.URL.RawQuery != "" {
		fullURL += "?" + original.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(ctx, original.Method, fullURL, nil)
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(body))
		req.ContentLength = int64(len(body))
	} else if original.Body != nil {
		req.Body = original.Body
	}
	req.Header = original.Header.Clone()
	req.Host = target.Host

	return r.client.Do(req)
}

func copyResponse(w http.ResponseWriter, resp *http.Response) error {
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	// The status line is already sent, so a mid-stream copy failure cannot be
	// turned into an error response; the caller aborts the connection.
	_, err := io.Copy(w, resp.Body)
	return err
}

// Store exposes the Redis store for admin APIs.
func (r *Router) Store() *RedisStore {
	return r.store
}

func statusCodeOrZero(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}
