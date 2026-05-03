package router

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/dhanushb/llm-gateway/internal/config"
	"github.com/dhanushb/llm-gateway/internal/providers"
)

// retryableStatus returns true for HTTP status codes that warrant a retry.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	}
	return false
}

// Selector picks healthy providers in priority order and retries with
// exponential backoff + full jitter, updating circuit-breaker state on
// each outcome.
type Selector struct {
	providers []providers.Provider
	breakers  []*Breaker
	tenants   map[string]config.TenantConfig // keyed by TenantID
}

func NewSelector(ps []providers.Provider, breakers []*Breaker, tenants []config.TenantConfig) *Selector {
	tm := make(map[string]config.TenantConfig, len(tenants))
	for _, t := range tenants {
		tm[t.ID] = t
	}
	return &Selector{
		providers: ps,
		breakers:  breakers,
		tenants:   tm,
	}
}

// Complete executes a completion request with retry and provider failover.
// It returns the first successful response or an error if all attempts fail.
func (s *Selector) Complete(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	tenant, ok := s.tenants[req.TenantID]
	if !ok {
		tenant = config.TenantConfig{
			MaxRetries:     3,
			InitialDelayMs: 100,
			MaxDelayMs:     30000,
		}
	}

	maxRetries := tenant.MaxRetries
	initialDelay := time.Duration(tenant.InitialDelayMs) * time.Millisecond
	maxDelay := time.Duration(tenant.MaxDelayMs) * time.Millisecond

	var lastErr error
	totalAttempts := 0

	for attempt := 0; attempt <= maxRetries; attempt++ {
		// Pick the first provider whose breaker allows a request.
		provIdx := -1
		for i, b := range s.breakers {
			if b.Allow() && s.providers[i].IsHealthy() {
				provIdx = i
				break
			}
		}
		if provIdx == -1 {
			return nil, fmt.Errorf("router: all providers unavailable")
		}

		totalAttempts++
		resp, err := s.providers[provIdx].Complete(ctx, req)
		if err == nil {
			s.breakers[provIdx].RecordSuccess()
			resp.Retries = totalAttempts - 1
			return resp, nil
		}

		// Classify the error.
		var provErr *providers.ProviderError
		if pe, ok := err.(*providers.ProviderError); ok {
			provErr = pe
		}

		isRetryable := provErr != nil && retryableStatus(provErr.StatusCode)
		if !isRetryable && provErr != nil {
			// Non-retryable 4xx — fail fast, don't count as breaker failure.
			return nil, err
		}

		s.breakers[provIdx].RecordFailure()
		lastErr = err

		if attempt == maxRetries {
			break
		}

		// Full jitter: sleep(rand[0, min(maxDelay, base * 2^attempt)])
		base := initialDelay * (1 << attempt)
		if base > maxDelay {
			base = maxDelay
		}
		jitter := rand.N(int64(base))

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(jitter)):
		}
	}

	return nil, fmt.Errorf("router: all retries exhausted: %w", lastErr)
}
