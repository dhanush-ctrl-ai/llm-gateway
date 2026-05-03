---
title: "feat: Build LLM gateway with five-layer middleware pipeline"
type: feat
status: active
date: 2026-05-03
origin: docs/brainstorms/2026-05-03-llm-gateway-requirements.md
---

# feat: Build LLM gateway with five-layer middleware pipeline

## Summary

Greenfield Go service that proxies internal LLM traffic through a five-layer pipeline — auth → rate limiter → router + retry → circuit breaker → async observability — across four providers (OpenAI, Anthropic, Gemini, Ollama). The primary outcome is per-developer cost attribution in Postgres; the reliability layer (circuit breaker, retry with full jitter) ships in the same v1. Uses chi v5, pgx/v5, `golang.org/x/time/rate`, and Go 1.22+ atomics throughout.

---

## Problem Frame

Each developer today calls LLM providers directly with their own API keys. Token spend is invisible, provider outages are unhandled, and each new application must integrate every provider SDK it uses. A central gateway moves all of this to one place. (See origin for full narrative.)

---

## Requirements

- R1. Each tenant (developer) is identified by a unique opaque API key validated on every inbound request.
- R2. Missing or invalid API keys return 401 before any other middleware runs.
- R3. Each tenant has an independent in-memory token bucket; consumption is weighted by estimated input tokens (`weight = estimatedTokens / 100`).
- R4. Requests that exhaust the tenant's bucket return 429 with a `Retry-After` header.
- R5. Buckets are lazily initialised on the tenant's first request.
- R6. The router iterates providers in operator-configured priority order and selects the first whose circuit breaker is closed and `IsHealthy()` returns true.
- R7. If no eligible provider exists, the gateway returns 503.
- R8. Failed requests retry with exponential backoff and full jitter; initial delay, max delay, and max retries are configurable per tenant (defaults: 100 ms / 30 s / 3).
- R9. HTTP 429, 500, 502, 503, 504 are retryable; all other 4xx are not.
- R10. The retry loop checks context cancellation at every backoff interval.
- R11. Each provider has an independent circuit breaker with three states: closed / open / half-open.
- R12. Circuit breaker failure counters use atomic operations — no mutex on the hot path.
- R13. In half-open state exactly one probe request is allowed; concurrent requests receive 503.
- R14. After every request a structured log entry is written asynchronously to Postgres — writing must not block the response path.
- R15. Each log entry includes: TraceID, TenantID, provider, model, input tokens, output tokens, CostUSD, latency ms, retries, error.
- R16. CostUSD is derived from the provider response's reported token counts multiplied by config-loaded per-model rates.

**Origin actors:** A1 (Developer / tenant), A2 (Gateway operator), A3 (LLM provider)

**Origin flows:** F1 (happy-path request), F2 (provider failure with retry), F3 (all providers unavailable)

**Origin acceptance examples:** AE1 (covers R6), AE2 (covers R7), AE3 (covers R9), AE4 (covers R13), AE5 (covers R10, R14)

---

## Scope Boundaries

- Redis-backed distributed rate limiting — single instance, in-memory is correct
- ClickHouse — Postgres JSONB is sufficient at team scale
- Streaming / SSE responses — v2
- Semantic caching, prompt versioning, fine-tuning, multi-modal inputs
- External dashboard or UI for cost reports
- OAuth, JWT, or any auth beyond opaque API key
- Dynamic provider priority at runtime
- Self-service tenant key issuance

### Deferred to Follow-Up Work

- Active per-provider health-check pings (`IsHealthy()` is passive-only in v1, derived from circuit breaker state)
- Prometheus / OpenTelemetry metrics (observability is Postgres structured logs only)
- Database migration tooling (schema applied as raw SQL at startup or manually)
- Streaming support (`Provider.Stream` interface stubbed but unexported)

---

## Context & Research

### Relevant Code and Patterns

- No prior Go code in this repo — greenfield. All patterns drawn from external research.
- chi v5 (`github.com/go-chi/chi/v5`) — stdlib-compatible middleware: `func(http.Handler) http.Handler`. Every middleware in this plan uses this exact signature.
- `golang.org/x/time/rate` — `ReserveN(t, n)` for token-weighted reservations; `sync.Map` + `LoadOrStore` for lazy per-tenant bucket initialization. Use `ReserveN` not `WaitN` — the gateway needs to return 429 immediately, not queue the caller.
- `sync/atomic` typed atomics (`atomic.Int32`, `atomic.Int64`, `atomic.Bool`) — declare as struct fields, never copy the containing struct after first use.
- `pgx/v5` + `pgxpool` — native JSONB: pass any Go struct as `$1` and pgx marshals it. Use `pgxpool.Pool` for concurrency; individual `pgx.Conn` is not safe to share.
- Bounded channel + worker goroutines — the only safe async-write pattern. A bare `go pool.Exec(...)` per request is an uncontrolled goroutine per RPS.
- `math/rand/v2` (Go 1.22+) — no seeding, no global lock. Use `rand.N(int64(ceiling))` for full-jitter sleep.

### Institutional Learnings

- No `docs/solutions/` entries yet — first project in this repo.

### External References

- [pkg.go.dev/golang.org/x/time/rate](https://pkg.go.dev/golang.org/x/time/rate)
- [pkg.go.dev/github.com/jackc/pgx/v5/pgxpool](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool)
- [github.com/go-chi/chi](https://github.com/go-chi/chi)
- AWS Architecture Blog: Exponential Backoff and Jitter — full-jitter formula `rand(0, min(cap, base × 2^attempt))`

---

## Key Technical Decisions

- **chi v5, not bare net/http or Gin/Echo:** chi gives middleware grouping and `r.Route()` without breaking stdlib handler compatibility. Gin/Echo require adapter shims to use community middleware — not acceptable for a gateway that is itself a middleware assembly.
- **`ReserveN` not `WaitN` for rate limiting:** `WaitN` blocks the goroutine until tokens are available. The gateway must return 429 immediately with a `Retry-After` header, not queue the caller. `ReserveN` returns a `Reservation` synchronously; inspect its `Delay()` to set the header, then `Cancel()` to return the tokens if not proceeding.
- **`IsHealthy()` is passive-only:** Returns `breaker.State() == Closed`. No active pings. Rationale: active health checks add a background goroutine per provider, DNS-resolve complexity, and false-positives when the health endpoint and inference endpoint have different availability. The circuit breaker captures real failure signal from live traffic.
- **Token estimation for rate limiting:** Character heuristic — `(sum of len(message.Content) for all messages) / 4`, minimum weight 1. The rate limiter is a budget guard, not a billing instrument. CostUSD billing uses actual response tokens (R16) and is independent of this estimate.
- **Retry re-invokes the router selector:** After each failed attempt the retry loop calls the router selector again — not the same provider. If a provider's circuit breaker opens mid-retry the next attempt naturally skips it. This eliminates a separate "fallback" mechanism.
- **Bounded channel + N worker goroutines for log writes:** Drop log entries when the channel is full (non-blocking `select`/`default`). The gateway's response path must never block waiting for Postgres. Dropped entries are counted via an internal counter; future v2 can surface this as a metric.
- **Config-loaded cost rates:** Per-model cost-per-token rates live in the YAML config file. No recompile to update; restart required. Format: `providers[].models[].input_cost_per_1k` and `output_cost_per_1k`.
- **Go 1.22+ module target:** Required for `math/rand/v2` (full-jitter), improved timer semantics, and `net/http` method-pattern routing (used for `/healthz`).
- **DB schema bootstrapped at startup:** `CREATE TABLE IF NOT EXISTS request_logs ...` runs once on startup. No migration framework in v1.

---

## Open Questions

### Resolved During Planning

- `IsHealthy()` implementation: passive derivation from circuit breaker state only. Active pings deferred to v2.
- Pre-request token estimation method: character heuristic (`chars / 4`, min 1). Sufficient for rate-limiting budget guard.
- Cost rate storage: YAML config file loaded at startup.

### Deferred to Implementation

- Exact pgxpool `MaxConns` and worker count tuning: depends on observed Postgres connection headroom at deployment time. Start with `MaxConns=10`, `workers=4`, adjust with `SELECT count(*) FROM pg_stat_activity`.
- `Retry-After` header value precision: `Reservation.Delay()` returns a `time.Duration`; round up to whole seconds for the header value per RFC 6585.
- Whether to surface dropped-log count as a structured log line or a future metric: implementation decision.

---

## Output Structure

```
llm-gateway/
├── cmd/
│   └── gateway/
│       └── main.go
├── internal/
│   ├── config/
│   │   └── config.go
│   ├── providers/
│   │   ├── provider.go          # Provider interface + shared types
│   │   ├── openai/
│   │   │   └── client.go
│   │   ├── anthropic/
│   │   │   └── client.go
│   │   ├── gemini/
│   │   │   └── client.go
│   │   └── ollama/
│   │       └── client.go
│   ├── middleware/
│   │   ├── auth.go
│   │   └── ratelimit.go
│   ├── router/
│   │   ├── breaker.go
│   │   └── selector.go
│   └── observe/
│       ├── logwriter.go
│       └── postgres.go
├── api/
│   └── v1/
│       ├── types.go
│       └── handler.go
├── config.example.yaml
├── go.mod
└── go.sum
```

---

## High-Level Technical Design

> *This illustrates the intended approach and is directional guidance for review, not implementation specification. The implementing agent should treat it as context, not code to reproduce.*

### Request flow (happy path and failure paths)

```mermaid
sequenceDiagram
    participant C  as Developer (A1)
    participant AM as Auth Middleware
    participant RL as Rate Limiter
    participant RS as Router + Retry
    participant CB as Circuit Breaker (per provider)
    participant P  as Provider (A3)
    participant LW as Log Writer (async)

    C->>AM: POST /v1/chat/completions
    alt invalid key
        AM-->>C: 401
    end
    AM->>RL: inject TenantID → context
    alt bucket exhausted
        RL-->>C: 429 Retry-After
    end
    RL->>RS: proceed

    loop retry (attempt 0..maxRetries)
        RS->>CB: Allow()?
        alt breaker open / half-open and probe taken
            CB-->>RS: false → try next provider
        end
        RS->>P: Complete(ctx, req)
        alt success
            P-->>RS: Response
            RS->>CB: RecordSuccess()
        else retryable error (429/5xx)
            P-->>RS: error
            RS->>CB: RecordFailure()
            RS->>RS: full-jitter sleep (check ctx.Done)
        else non-retryable (other 4xx)
            P-->>RS: error
            RS-->>C: propagate immediately
        end
    end

    alt all retries failed / all providers open
        RS-->>C: 503
    else success
        RS-->>C: 200 Response
    end

    RS-)LW: send RequestLog to channel (non-blocking)
    LW->>LW: worker drains channel → INSERT INTO request_logs
```

### Circuit breaker state machine

```mermaid
stateDiagram-v2
    [*] --> Closed
    Closed --> Open : failures ≥ threshold (window)
    Open --> HalfOpen : openTimeout elapsed
    HalfOpen --> Closed : probe success (successes ≥ threshold)
    HalfOpen --> Open : probe failure
    Closed --> Closed : RecordSuccess (reset counter)
```

---

## Implementation Units

- U1. **Project scaffold and shared types**

**Goal:** Initialise the Go module, create the directory skeleton, define the `Provider` interface and all shared request/response types used across every other unit.

**Requirements:** R1 (TenantID on Request), R6 (Provider interface), R11 (Provider.Name/IsHealthy stubs)

**Dependencies:** None

**Files:**
- Create: `go.mod`
- Create: `go.sum` (after `go mod tidy`)
- Create: `internal/providers/provider.go`
- Create: `api/v1/types.go`

**Approach:**
- `go.mod` declares module `github.com/<org>/llm-gateway` and requires Go 1.22.
- `Provider` interface: `Complete(ctx, *Request) (*Response, error)`, `Name() string`, `IsHealthy() bool`. `Stream` omitted from the interface in v1 — not stubbed in the exported interface to avoid false expectations.
- `Request` struct: Model, Messages ([]Message), MaxTokens, Temperature, Stream (bool, always false in v1), TenantID.
- `Response` struct: Content, InputTokens, OutputTokens, ProviderUsed, LatencyMs, Retries.
- `Message` struct: Role, Content.
- `ProviderError` type wrapping HTTP status + upstream message — used by retry/CB logic to inspect status code without string matching.

**Patterns to follow:** Flat internal package layout; no sub-packages until a package has 3+ files with orthogonal concerns.

**Test scenarios:**
Test expectation: none — pure scaffolding and type definitions, no behaviour to assert.

**Verification:**
- `go build ./...` succeeds with no errors.
- `go vet ./...` is clean.

---

- U2. **Config loading**

**Goal:** Load all operator-supplied configuration from a YAML file at startup into a single typed `Config` struct accessible throughout the gateway.

**Requirements:** R3 (rate limit per tenant), R8 (retry defaults per tenant), R11 (CB thresholds), R16 (cost rates)

**Dependencies:** U1

**Files:**
- Create: `internal/config/config.go`
- Create: `internal/config/config_test.go`
- Create: `config.example.yaml`

**Approach:**
- Single `Config` struct with nested structs: `Server` (port, read/write timeouts), `Postgres` (DSN, pool settings), `Providers` ([]ProviderConfig — name, API key, base URL, priority order), `Tenants` ([]TenantConfig — ID, API key hash, rate limit tokens/sec, burst, max retries), `CostRates` (map[provider][model] → InputPer1k, OutputPer1k).
- Load with `os.ReadFile` + `encoding/yaml` (standard `gopkg.in/yaml.v3`). No reflection-based env tag library to keep dependencies lean.
- `LoadConfig(path string) (*Config, error)` validates required fields (at minimum: at least one provider, at least one tenant, valid Postgres DSN format) and returns a descriptive error on missing fields.
- Provider priority order is the slice index in `Providers[]` — first entry is highest priority.
- Tenant API keys stored as-is in config (operator-managed secrets); hashing is a v2 concern.

**Patterns to follow:** Single `Config` struct passed by pointer to constructors; no global config variable.

**Test scenarios:**
- Happy path: valid YAML with one provider and one tenant loads without error; all fields populated correctly.
- Edge case: YAML file not found → error wrapping the OS error with a helpful message.
- Edge case: required field `providers` is empty slice → validation error naming the field.
- Edge case: duplicate tenant API keys in config → validation error.
- Edge case: cost rates missing for a model used in test → `CostRates` lookup returns zero (no panic).
- Edge case: negative rate limit tokens/sec → validation error.

**Verification:**
- `go test ./internal/config/...` passes.
- `LoadConfig("config.example.yaml")` returns a non-nil Config with no error.

---

- U3. **Provider implementations**

**Goal:** Implement the `Provider` interface for OpenAI, Anthropic, Gemini, and Ollama. Each client translates the gateway's `Request` to the provider's wire format, calls the provider's HTTP API, and translates the response back to `*Response`.

**Requirements:** R6 (Provider interface), R9 (surface HTTP status codes as ProviderError), R16 (return InputTokens + OutputTokens from provider response)

**Dependencies:** U1, U2

**Files:**
- Create: `internal/providers/openai/client.go`
- Create: `internal/providers/openai/client_test.go`
- Create: `internal/providers/anthropic/client.go`
- Create: `internal/providers/anthropic/client_test.go`
- Create: `internal/providers/gemini/client.go`
- Create: `internal/providers/gemini/client_test.go`
- Create: `internal/providers/ollama/client.go`
- Create: `internal/providers/ollama/client_test.go`

**Approach:**
- Each provider struct embeds `http.Client` (with a configured timeout), base URL, and API key. Constructed via `New(cfg ProviderConfig) *Client`.
- `Complete` builds the provider-specific JSON request body, sets required auth headers (Bearer token for OpenAI/Gemini, `x-api-key` + `anthropic-version` for Anthropic, no auth for Ollama), POSTs it, decodes the response JSON, and maps `usage.prompt_tokens`/`completion_tokens` (OpenAI/Ollama), `usage.input_tokens`/`output_tokens` (Anthropic), `usageMetadata.promptTokenCount`/`candidatesTokenCount` (Gemini) to `Response.InputTokens` / `Response.OutputTokens`.
- Non-2xx responses construct a `ProviderError{StatusCode: <http status>, Message: <body excerpt>}` and return it as the error.
- `IsHealthy()` always returns `true` in v1 — the circuit breaker state is the health signal (see Key Technical Decisions). The router's eligibility check calls `breaker.Allow()` separately.
- `Name()` returns the provider string that appears in log entries (e.g., `"openai"`, `"anthropic"`).
- Tests use `httptest.NewServer` to mock the provider endpoint — no real network calls in unit tests.

**Patterns to follow:** `http.Client` with explicit timeout; `context`-aware `http.NewRequestWithContext`; `json.NewDecoder(resp.Body).Decode(&out)` not `json.Unmarshal(ioutil.ReadAll(...))`.

**Test scenarios:**
- Happy path (each provider): mock returns 200 with a well-formed response body → `Response.InputTokens`, `OutputTokens`, `Content` populated correctly.
- Error path: mock returns 429 → `ProviderError.StatusCode == 429`.
- Error path: mock returns 500 → `ProviderError.StatusCode == 500`.
- Error path: mock returns 422 → `ProviderError.StatusCode == 422`.
- Error path: mock server closes connection without responding → error returned (not panic).
- Context cancellation: `httptest` server delays; caller cancels context → `Complete` returns `ctx.Err()`.
- Edge case: response body missing `usage` field → `InputTokens` and `OutputTokens` are 0, not a panic.

**Verification:**
- `go test ./internal/providers/...` passes with no real HTTP calls.
- Each provider client compiles and satisfies the `Provider` interface (enforced by `var _ providers.Provider = (*Client)(nil)` compile-time assertion in each package).

---

- U4. **Circuit breaker**

**Goal:** Implement a lock-free, three-state circuit breaker (closed / open / half-open) per provider using Go typed atomics. Exactly one probe is allowed in half-open state.

**Requirements:** R11, R12, R13

**Dependencies:** U1

**Files:**
- Create: `internal/router/breaker.go`
- Create: `internal/router/breaker_test.go`

**Approach:**
- `CircuitBreaker` struct fields: `state atomic.Int32` (0=closed, 1=open, 2=half-open), `failures atomic.Int64`, `openedAt atomic.Int64` (Unix nanoseconds), `probeInFlight atomic.Bool`, plus immutable config (failureThreshold int64, openTimeout time.Duration).
- `Allow() bool`: closed → true; open → check elapsed time; if elapsed → CAS open→half-open (reset probeInFlight), then CAS probeInFlight false→true; half-open → CAS probeInFlight false→true (exactly one wins).
- `RecordSuccess()`: closed → reset failures; half-open → clear probeInFlight, transition to closed.
- `RecordFailure()`: closed → increment failures, open if threshold reached (store openedAt); half-open → reopen immediately (store openedAt), clear probeInFlight.
- `State() int32` accessor for `IsHealthy()` in providers (unused in v1 but makes the state observable for tests).
- No mutex anywhere. The `atomic.Bool.CompareAndSwap(false, true)` in `Allow()` guarantees at most one goroutine gets `true` for the probe.

**Technical design:**
```
Allow():
  state = state.Load()
  if state == Closed:  return true
  if state == Open:
    if time.Since(unix(openedAt.Load())) < openTimeout: return false
    if state.CAS(Open, HalfOpen): probeInFlight.Store(false)
    // fall through to HalfOpen
  if state == HalfOpen:
    return probeInFlight.CAS(false, true)  // exactly one wins
```
*Directional guidance, not implementation specification.*

**Patterns to follow:** `atomic.Int32`, `atomic.Bool` as struct fields; `time.Unix(0, ns)` to reconstruct time from stored nanoseconds.

**Test scenarios:**
- Happy path: new breaker allows requests (closed state).
- State transition: `failureThreshold` failures → state becomes open, subsequent `Allow()` returns false.
- State transition: after `openTimeout`, `Allow()` returns true for the first caller (probe); second caller gets false. **Covers AE4.**
- Probe success: `RecordSuccess()` in half-open → state returns to closed.
- Probe failure: `RecordFailure()` in half-open → state returns to open, `openedAt` resets.
- Concurrency: 100 goroutines call `Allow()` simultaneously on a half-open breaker → exactly 1 returns true (verified with `atomic.Int64` counter in test).
- `RecordSuccess()` in closed state resets failure counter to 0.
- Failure counter below threshold: failures increment but state remains closed.

**Verification:**
- `go test -race ./internal/router/... -run TestCircuitBreaker` passes with no data races detected.
- All state transition scenarios pass deterministically.

---

- U5. **Router and retry orchestration**

**Goal:** Implement provider selection (priority-ordered, circuit-breaker-gated) and the retry loop (exponential backoff with full jitter, context-aware, re-invokes selector after each failure).

**Requirements:** R6, R7, R8, R9, R10, R11 (CB integration)

**Dependencies:** U1, U3, U4

**Files:**
- Create: `internal/router/selector.go`
- Create: `internal/router/selector_test.go`

**Approach:**
- `Router` struct: `[]providers.Provider` (priority order), `map[string]*CircuitBreaker` (keyed by provider name), `RetryConfig` (initial, max delay, max retries — defaults per requirements).
- `Execute(ctx, req) (*Response, int retries, error)`: outer retry loop (0..maxRetries); inner: iterate providers in priority order, call `breaker.Allow()`, call `provider.Complete(ctx, req)`, on success call `breaker.RecordSuccess()` and return; on `ProviderError` check if retryable — if not, return immediately; if retryable, call `breaker.RecordFailure()`, sleep with full jitter (checking `ctx.Done()`), then loop.
- Retryable status codes: 429, 500, 502, 503, 504. All other errors (including non-HTTP errors like network timeouts) are retryable. Non-retryable: any 4xx not in the retryable set.
- `isRetryable(err error) bool`: type-asserts to `ProviderError`, checks `StatusCode`. Network errors (not a `ProviderError`) are retryable.
- Full-jitter sleep: `rand.N(int64(min(maxDelay, initialDelay * 2^attempt)))` using `math/rand/v2`.
- Returns 503 sentinel error when all providers are skipped (all breakers open) on every attempt in a retry round.
- `retries` return value counts actual provider calls minus 1 (0 for first-attempt success).

**Patterns to follow:** `math/rand/v2` for jitter; `select { case <-time.After(sleep): case <-ctx.Done(): return ctx.Err() }` for cancellable sleep.

**Test scenarios:**
- Happy path: first provider healthy, returns success on attempt 0 → retries == 0. **Covers AE1.**
- Fallback: first provider's breaker open, second healthy → second provider selected. **Covers AE1, F2.**
- All providers' breakers open → returns 503-sentinel error. **Covers AE2, F3.**
- Non-retryable 422 → returns immediately, no sleep, retries == 0. **Covers AE3.**
- Retryable 500 → retries up to maxRetries, each with positive sleep duration.
- Context cancelled during backoff sleep → returns `ctx.Err()`, loop stops. **Covers AE5 (retry side).**
- Provider's breaker opens mid-retry (after recoding failures in earlier attempts) → subsequent attempt selects next provider.
- Max retries exhausted → returns last error.
- Jitter: sleep durations are non-negative and ≤ maxDelay (verified over 1000 iterations).

**Verification:**
- `go test -race ./internal/router/...` passes.
- With mock providers injected, all AE1–AE3 scenarios pass deterministically.

---

- U6. **Auth middleware**

**Goal:** Validate the tenant API key on every inbound request, return 401 before other middleware runs on failure, and inject the resolved TenantID into the request context on success.

**Requirements:** R1, R2

**Dependencies:** U1, U2

**Files:**
- Create: `internal/middleware/auth.go`
- Create: `internal/middleware/auth_test.go`

**Approach:**
- `NewAuthMiddleware(tenants []TenantConfig) func(http.Handler) http.Handler` — builds a `map[string]TenantConfig` at construction time keyed by API key for O(1) lookup.
- Extracts the key from the `Authorization: Bearer <key>` header. Falls back to the raw `Authorization` value if no "Bearer " prefix (lenient).
- Missing header or unrecognised key → `http.Error(w, "Unauthorized", 401)` and return (does not call `next`).
- Valid key → inject `TenantID` into context via a typed context key (unexported type to prevent collisions); call `next.ServeHTTP`.
- Downstream handlers and middleware retrieve TenantID via a package-level `TenantIDFromContext(ctx) string` helper.

**Patterns to follow:** Typed context key pattern (`type contextKey int; const tenantKey contextKey = iota`); middleware signature `func(http.Handler) http.Handler`.

**Test scenarios:**
- Happy path: valid `Authorization: Bearer <key>` header → next handler called; TenantID retrievable from context.
- Error: missing `Authorization` header → 401, next handler not called.
- Error: `Authorization: Bearer invalid-key` → 401, next handler not called.
- Error: `Authorization: notbearer` with invalid key → 401.
- Happy path: `Authorization: <key>` without "Bearer" prefix but valid key → 200 (lenient fallback).
- Isolation: two different valid keys resolve to their respective TenantIDs.

**Verification:**
- `go test ./internal/middleware/... -run TestAuth` passes.
- 401 response body is non-empty (prevents empty response bodies that confuse HTTP clients).

---

- U7. **Rate limiter middleware**

**Goal:** Enforce per-tenant token-weighted rate limits using an in-memory token bucket per tenant. Exhausted buckets return 429 with a `Retry-After` header. Buckets are lazily initialised.

**Requirements:** R3, R4, R5

**Dependencies:** U1, U2, U6 (TenantID must be in context)

**Files:**
- Create: `internal/middleware/ratelimit.go`
- Create: `internal/middleware/ratelimit_test.go`

**Approach:**
- `NewRateLimiter(cfg RateLimitConfig) func(http.Handler) http.Handler` — wraps a `sync.Map` keyed by TenantID → `*rate.Limiter`.
- Bucket creation: `Load` fast path; on miss, `LoadOrStore(key, rate.NewLimiter(r, burst))` — discards loser's allocation if two goroutines race.
- Token weight: `weight = sum(len(msg.Content) for msg in req.Messages) / 4`; clamp to minimum 1.
- Request body must be decoded to compute weight. Decode into the gateway's `Request` type, re-encode into a new `io.NopCloser` for downstream handlers (body is consumed once).
- Use `lim.ReserveN(time.Now(), weight)`: if `!r.OK()` (burst < weight) return 429 immediately. Otherwise inspect `r.Delay()`. If delay > 0 set `Retry-After: <ceil(delay.Seconds())>` header and return 429 (cancel the reservation). If delay == 0 proceed.
- The `Retry-After` value is `math.Ceil(r.Delay().Seconds())` formatted as an integer string per RFC 6585.
- A cleanup goroutine (started in the constructor, stopped via context) evicts stale entries using `sync.Map.Range` + `Delete` after a configurable TTL (default 1 hour) — prevents unbounded map growth.

**Patterns to follow:** `sync.Map` + `LoadOrStore`; `rate.ReserveN` not `WaitN`; `io.NopCloser(bytes.NewReader(body))` for body re-use.

**Test scenarios:**
- Happy path: bucket has capacity, request proceeds to next handler.
- Happy path: bucket lazily created on first request for a new TenantID (no pre-population). **Covers R5.**
- Error: `ReserveN` returns delay > 0 → 429 with `Retry-After` header set to a positive integer. **Covers R4.**
- Edge case: `estimatedTokens < 100` → weight clamped to 1, not 0 (which would panic `ReserveN`).
- Edge case: `estimatedTokens == 0` (empty messages) → weight == 1, proceeds.
- Isolation: tenant A exhausting their bucket does not affect tenant B's bucket.
- Concurrency: 50 goroutines using the same TenantID — no data races (run with `-race`).
- Cleanup: after TTL, a bucket entry is removed from the map (test with a short TTL and time advance).

**Verification:**
- `go test -race ./internal/middleware/... -run TestRateLimit` passes.
- `Retry-After` header value is always a positive integer when 429 is returned.

---

- U8. **Observability: log writer and Postgres schema**

**Goal:** Implement the async structured log pipeline — a bounded channel fed by the request handler, drained by N worker goroutines that INSERT into a Postgres JSONB table. Schema is bootstrapped at gateway startup.

**Requirements:** R14, R15, R16

**Dependencies:** U1, U2

**Files:**
- Create: `internal/observe/logwriter.go`
- Create: `internal/observe/postgres.go`
- Create: `internal/observe/logwriter_test.go`

**Approach:**
- `RequestLog` struct (all R15 fields): `TraceID string`, `TenantID string`, `Provider string`, `Model string`, `InputTokens int`, `OutputTokens int`, `CostUSD float64`, `LatencyMs int64`, `Retries int`, `Error string`. JSON-tagged for JSONB storage.
- `LogWriter` struct: `ch chan RequestLog` (buffered, e.g. 4096), `pool *pgxpool.Pool`, `wg sync.WaitGroup`.
- `NewLogWriter(pool, bufSize, workers int) *LogWriter` — starts `workers` goroutines, each ranging over `ch`.
- `Write(log RequestLog)`: non-blocking `select { case lw.ch <- log: default: /* drop */ }`. No return value — fire and forget.
- Worker: `INSERT INTO request_logs (data, created_at) VALUES ($1, NOW())` with a 5-second timeout context. Log (`slog.Error`) on insert failure but do not propagate.
- `Shutdown()`: `close(lw.ch)` then `lw.wg.Wait()` — drains in-flight entries.
- `CostUSD` calculation in the calling handler (not inside LogWriter): `(InputTokens/1000.0 * inputRate) + (OutputTokens/1000.0 * outputRate)` using rates from config.
- `postgres.go`: `InitSchema(ctx, pool)` runs `CREATE TABLE IF NOT EXISTS request_logs (id BIGSERIAL PRIMARY KEY, data JSONB NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT NOW())` and `CREATE INDEX IF NOT EXISTS request_logs_tenant_idx ON request_logs ((data->>'TenantID'))`.

**Patterns to follow:** Bounded channel + `sync.WaitGroup` for lifecycle; pgx JSONB — pass `RequestLog` struct directly as `$1` parameter.

**Test scenarios:**
- Happy path: `Write` sends a log entry; worker inserts it into Postgres (use `pgxtest` or a test container if available, else mock pool interface).
- Error path: log entry written with non-empty `Error` field when provider fails — field persists in the struct passed to `Write`. **Covers AE5 (observability side).**
- Back-pressure: channel full → `Write` returns immediately without blocking (non-blocking drop). **Covers R14.**
- Shutdown: after `Shutdown()`, all entries sent before `close(ch)` have been inserted (drain verified).
- Field completeness: a `RequestLog` with all 10 fields round-trips through JSONB and is retrievable as a Go struct (integration test).
- `CostUSD` non-negative: for a response with 100 input + 50 output tokens and a known rate, verify the computed value matches expectation.

**Verification:**
- `go test ./internal/observe/...` passes.
- `Shutdown()` returns within a bounded time even under load.
- `CREATE TABLE IF NOT EXISTS` is idempotent — calling `InitSchema` twice does not error.

---

- U9. **HTTP handler and server wiring**

**Goal:** Assemble the chi router with the full middleware chain, implement the `/v1/chat/completions` handler and `/healthz` endpoint, wire all dependencies, and start the HTTP server with graceful shutdown.

**Requirements:** R1–R16 (end-to-end), F1, F2, F3, AE1–AE5

**Dependencies:** U2, U3, U4, U5, U6, U7, U8

**Files:**
- Create: `api/v1/handler.go`
- Create: `api/v1/handler_test.go`
- Create: `cmd/gateway/main.go`

**Approach:**
- `cmd/gateway/main.go` is wiring only (target < 100 lines): load config → init pgxpool → init LogWriter → construct providers → construct Router → build chi router → start server → block on `os.Signal` (SIGINT/SIGTERM) → graceful shutdown (`srv.Shutdown(ctx)` with 30-second deadline, then `logWriter.Shutdown()`).
- Chi router:
  - `r.Use(middleware.RealIP, middleware.RequestID, middleware.Recoverer)`
  - `r.Get("/healthz", ...)` — no auth, no rate limit; returns `{"status":"ok"}`.
  - `r.Route("/v1", func(r) { r.Use(auth.Middleware); r.Use(ratelimit.Middleware); r.Post("/chat/completions", handler) })`
- `handler.go` (`ChatCompletionsHandler`): decode body into `*Request`, set `TenantID` from context, call `router.Execute(ctx, req)`, compute `CostUSD`, build `RequestLog`, call `logWriter.Write(log)`, encode `*Response` as JSON response.
- TraceID sourced from `middleware.GetReqID(r.Context())` (chi built-in request ID middleware).
- On 503 from router: write `{"error":"all providers unavailable"}` with status 503.
- On non-retryable provider error: proxy the status code and message.
- `Content-Type: application/json` on all responses.
- `handler_test.go` uses `httptest.NewRecorder` + `httptest.NewServer` for mock providers; injects a real chi router with real middleware chain.

**Patterns to follow:** `chi.NewRouter()`, `r.Use()` for middleware, `r.Route()` for grouped routes; `json.NewDecoder(r.Body).Decode(&req)` for request body; `json.NewEncoder(w).Encode(&resp)` for response.

**Test scenarios:**
- Happy path: POST `/v1/chat/completions` with valid key and mock provider returning 200 → handler returns 200 JSON with Content-Type header. **Covers F1.**
- Integration: TraceID appears in both the JSON response (via `Response.ProviderUsed` or a header) and the log entry.
- Auth failure: missing Authorization header → 401 before rate limiter or router are invoked.
- Rate limit: bucket exhausted → 429 with `Retry-After`.
- All providers down (mock breakers open) → 503 with error JSON body. **Covers F3, AE2.**
- Provider returns 500 → retried; mock succeeds on attempt 2 → 200 with `Retries: 1` in response. **Covers F2.**
- Non-retryable 422 from provider → proxied status code returned, no retry. **Covers AE3.**
- Context cancelled mid-request → handler returns; log entry written with error field. **Covers AE5.**
- `/healthz` returns 200 without an Authorization header.
- Graceful shutdown: in-flight request completes before server exits.

**Verification:**
- `go test ./api/v1/... -race` passes.
- `go build ./cmd/gateway/` produces a binary.
- End-to-end smoke test: binary starts, `/healthz` returns 200, a single mocked provider call returns a response, Postgres log entry is present.

---

## System-Wide Impact

- **Interaction graph:** All five middleware layers run for every `/v1/*` request. Auth injects TenantID consumed by rate limiter and observability. Router + retry is the sole caller of provider `Complete`. Log writer is the sole writer to `request_logs`.
- **Error propagation:** Auth errors short-circuit to 401. Rate limit errors short-circuit to 429. Router exhaustion returns 503. Provider non-retryable errors are proxied with their status code. All error paths write a log entry (Error field populated).
- **State lifecycle risks:** Circuit breaker state is process-local — a restart resets all breakers to closed. Rate limiter buckets are process-local — a restart refills all buckets. Neither is persisted. This is intentional for a single-instance deployment.
- **API surface parity:** The `/v1/chat/completions` path uses an OpenAI-compatible request/response envelope so existing OpenAI SDK clients work with a base-URL swap. Anthropic, Gemini, and Ollama wire formats are translated internally.
- **Integration coverage:** U9 integration tests are the only place where all five middleware layers run together. Unit tests for U4–U8 use mock dependencies. The integration test in U9 must exercise at least F1, F2, F3 end-to-end.
- **Unchanged invariants:** The `Provider` interface contract (`Complete`, `Name`, `IsHealthy`) is the only extension point for adding new providers. Middleware layers have no knowledge of provider internals.

---

## Risks & Dependencies

| Risk | Mitigation |
|------|------------|
| Provider API response schemas change (e.g. Anthropic adds a new token field) | Provider clients return zero for unknown fields; no panic. Monitored via CostUSD anomalies in Postgres. |
| Rate limiter burst set too low → legitimate requests rejected at startup | Document in `config.example.yaml` with recommended burst = 10× tokens/sec. Operator-tunable. |
| Log writer channel fills under load → silent log drops | Channel-full drop is intentional to protect response path. Drop events logged via `slog.Warn`. Add a `droppedLogs` counter queryable via `/healthz` in v2. |
| Circuit breaker threshold misconfigured → cascades (too sensitive) or never trips (too lenient) | Document defaults in config example. Operator-tunable per provider. |
| Postgres connection pool exhausted → log writes fail silently | Pool sized conservatively (MaxConns=10). Write failures logged via `slog.Error`. Response path is unaffected. |
| `ReserveN(t, n)` panics if `n > burst` | Clamp weight from above at burst size before calling `ReserveN`. Validated in rate limiter unit tests. |

---

## Documentation / Operational Notes

- `config.example.yaml` must ship with the binary and document every field with comments.
- Operators add tenants by editing the config file and restarting the gateway.
- Cost query to get per-developer spend: `SELECT data->>'TenantID', SUM((data->>'CostUSD')::float) FROM request_logs WHERE created_at > NOW() - INTERVAL '30 days' GROUP BY 1 ORDER BY 2 DESC`.
- The Postgres table has a GIN index on `data->>'TenantID'` for query performance.

---

## Sources & References

- **Origin document:** [docs/brainstorms/2026-05-03-llm-gateway-requirements.md](docs/brainstorms/2026-05-03-llm-gateway-requirements.md)
- External: [pkg.go.dev/golang.org/x/time/rate](https://pkg.go.dev/golang.org/x/time/rate)
- External: [pkg.go.dev/github.com/jackc/pgx/v5/pgxpool](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool)
- External: [github.com/go-chi/chi](https://github.com/go-chi/chi)
- External: AWS Architecture Blog — Exponential Backoff and Jitter (full-jitter formula)
