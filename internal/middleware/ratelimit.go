package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/dhanushb/llm-gateway/internal/config"
	"golang.org/x/time/rate"
)

// bucket wraps a rate.Limiter with its configuration so we can derive
// Retry-After without storing it separately.
type bucket struct {
	limiter *rate.Limiter
	rate    float64 // tokens/sec
}

type rateLimiter struct {
	cfg     *config.Config
	buckets sync.Map // tenantID → *bucket
}

// estimateTokens uses a character heuristic: total chars / 4, minimum 1.
func estimateTokens(messages []json.RawMessage) int {
	total := 0
	for _, m := range messages {
		total += len(m)
	}
	est := total / 4
	if est < 1 {
		est = 1
	}
	return est
}

func (rl *rateLimiter) bucketFor(tenantID string) *bucket {
	tenant, ok := rl.cfg.TenantByID(tenantID)
	if !ok {
		// Fallback: very restrictive limiter if tenant not found (shouldn't happen after auth).
		const fallbackRate = 1.0
		v, _ := rl.buckets.LoadOrStore(tenantID, &bucket{
			limiter: rate.NewLimiter(rate.Limit(fallbackRate), 10),
			rate:    fallbackRate,
		})
		return v.(*bucket)
	}

	v, _ := rl.buckets.LoadOrStore(tenantID, &bucket{
		limiter: rate.NewLimiter(rate.Limit(tenant.RateTokensPerSec), tenant.Burst),
		rate:    tenant.RateTokensPerSec,
	})
	return v.(*bucket)
}

// RateLimit returns a chi-compatible middleware that enforces per-tenant
// token-bucket rate limits. It reads the request body to estimate token weight,
// then re-buffers it so downstream handlers can read it again.
func RateLimit(cfg *config.Config) func(http.Handler) http.Handler {
	rl := &rateLimiter{cfg: cfg}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tenantID := TenantIDFromContext(r.Context())

			// Read and re-buffer the body.
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // 1 MiB cap
			if err != nil {
				http.Error(w, `{"error":"failed to read request body"}`, http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))

			// Parse just enough to estimate tokens.
			var partial struct {
				Messages []json.RawMessage `json:"messages"`
			}
			_ = json.Unmarshal(body, &partial)
			weight := estimateTokens(partial.Messages) / 100
			if weight < 1 {
				weight = 1
			}

			bkt := rl.bucketFor(tenantID)
			r2 := bkt.limiter.ReserveN(time.Now(), weight)
			if !r2.OK() || r2.Delay() > 0 {
				r2.Cancel()
				retryAfter := int(1.0 / bkt.rate * float64(weight))
				if retryAfter < 1 {
					retryAfter = 1
				}
				w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfter))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate limit exceeded"}`))
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
