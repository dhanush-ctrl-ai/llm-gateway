package middleware

import (
	"context"
	"net/http"

	"github.com/dhanushb/llm-gateway/internal/config"
)

type contextKey int

const tenantIDKey contextKey = iota

// TenantIDFromContext retrieves the tenant ID injected by Auth middleware.
func TenantIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(tenantIDKey).(string)
	return v
}

// Auth validates the X-API-Key header against the tenant roster and
// injects the matching tenant ID into the request context.
func Auth(cfg *config.Config) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("X-API-Key")
			if key == "" {
				http.Error(w, `{"error":"missing X-API-Key header"}`, http.StatusUnauthorized)
				return
			}
			tenant, ok := cfg.TenantByKey(key)
			if !ok {
				http.Error(w, `{"error":"invalid API key"}`, http.StatusUnauthorized)
				return
			}
			ctx := context.WithValue(r.Context(), tenantIDKey, tenant.ID)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
