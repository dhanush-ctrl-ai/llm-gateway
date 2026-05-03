---
date: 2026-05-03
topic: llm-gateway
---

# LLM Gateway

## Summary

A single-instance Go HTTP gateway that routes internal team LLM traffic through a five-layer middleware pipeline (auth → rate limit → router → retry + circuit breaker → observability), providing per-developer cost attribution across OpenAI, Anthropic, Gemini, and Ollama. The primary deliverable is structured cost logging per developer; reliability features (circuit breaker, retry) ship alongside in the same v1.

---

## Problem Frame

The team uses four LLM providers (OpenAI, Anthropic, Gemini, Ollama) but each developer manages their own API keys and calls providers directly. Token spend is opaque — there is no way to see who is spending what, on which provider, at what rate. When a provider has an outage, the affected developer has no automatic fallback. Adding a new provider requires integration changes in every application that calls it.

A centralized gateway collapses provider integration to a single point, attributes every request to a developer, and records the token counts and cost in a queryable store.

---

## Actors

- A1. **Developer (tenant):** Internal team member who sends LLM requests to the gateway using their own API key instead of calling providers directly.
- A2. **Gateway operator:** Team member who configures tenant API keys, quota limits, provider priority order, and circuit breaker thresholds at startup.
- A3. **LLM provider:** External service (OpenAI, Anthropic, Gemini) or local service (Ollama) that handles model inference.

---

## Key Flows

- F1. **Happy-path request**
  - **Trigger:** Developer sends a POST request with a valid API key and a model/messages payload.
  - **Actors:** A1, A3
  - **Steps:** Auth validates the key → rate limiter checks the tenant bucket → router selects the highest-priority healthy provider → request forwarded to provider → response returned to caller → observability entry written asynchronously.
  - **Outcome:** Developer receives a response; a cost log entry lands in Postgres.
  - **Covered by:** R1, R3, R6, R14, R15

- F2. **Provider failure with retry**
  - **Trigger:** Provider returns a retryable error (429, 500, 502, 503, 504).
  - **Actors:** A1, A3
  - **Steps:** Retry layer applies exponential backoff with full jitter → retries up to the configured maximum → on final failure, records the error and increments the circuit breaker failure counter.
  - **Outcome:** If a retry succeeds, caller receives a response with `Retries > 0`; if all retries fail, caller receives the provider error.
  - **Covered by:** R8, R9, R10, R11

- F3. **All providers unavailable**
  - **Trigger:** Every provider's circuit breaker is open or `IsHealthy()` returns false.
  - **Actors:** A1
  - **Steps:** Router iterates all providers, finds none eligible, returns 503 immediately.
  - **Outcome:** Caller receives 503; observability entry is written with the error field populated.
  - **Covered by:** R7, R14

---

## Requirements

**Auth**

- R1. Each tenant (developer) is identified by a unique opaque API key validated on every inbound request.
- R2. Missing or invalid API keys return 401 before any other middleware runs.

**Rate limiting**

- R3. Each tenant has an independent in-memory token bucket; consumption is weighted by estimated input tokens (`weight = estimatedTokens / 100`).
- R4. Requests that exhaust the tenant's bucket return 429 with a `Retry-After` header indicating when capacity will be available.
- R5. Buckets are lazily initialised — a bucket is created on the tenant's first request, not at gateway startup.

**Router**

- R6. The router iterates providers in operator-configured priority order and selects the first whose circuit breaker is closed and `IsHealthy()` returns true.
- R7. If no eligible provider exists, the gateway returns 503.

**Retry and circuit breaker**

- R8. Failed requests are retried with exponential backoff and full jitter; initial delay, maximum delay, and maximum retry count are configurable per tenant (defaults: 100 ms initial, 30 s max, 3 retries).
- R9. HTTP 429, 500, 502, 503, and 504 responses from a provider are retryable; all other 4xx responses are not.
- R10. The retry loop checks for context cancellation at every backoff interval and aborts early if the caller's context is cancelled.
- R11. Each provider has an independent circuit breaker with three states: closed (normal), open (provider skipped), and half-open (one probe allowed after the reset window elapses).
- R12. Circuit breaker failure counters use atomic operations — no mutex on the request path.
- R13. In half-open state, exactly one probe request is allowed through; concurrent requests during this window receive 503.

**Observability**

- R14. After every request — successful or failed — a structured log entry is written asynchronously to Postgres; the write must not block the response path.
- R15. Each log entry includes: `TraceID`, `TenantID`, provider name, model, input token count, output token count, cost in USD, latency in milliseconds, retry count, and error string (empty on success).
- R16. `CostUSD` is derived from the provider response's reported token counts — not from pre-request estimation.

---

## Acceptance Examples

- AE1. **Covers R6.** Given OpenAI's circuit breaker is open and Anthropic's is closed and healthy, when a request arrives with no provider preference, the router selects Anthropic without attempting OpenAI.
- AE2. **Covers R7.** Given all four providers have open circuit breakers, when any request arrives, the gateway immediately returns 503 and logs the failure.
- AE3. **Covers R9.** Given a provider returns 422 (Unprocessable Entity), the gateway does not retry; it returns the 422 to the caller and does not increment the circuit breaker failure counter.
- AE4. **Covers R13.** Given OpenAI's circuit breaker is half-open, when two requests arrive concurrently, exactly one is forwarded as a probe; the other receives 503.
- AE5. **Covers R10, R14.** Given the caller cancels their context mid-flight, the retry loop stops at the next backoff check, and an observability entry is written with the cancellation error recorded.

---

## Success Criteria

- Any team member can query Postgres to see their own token spend broken down by provider and model for any time window.
- A single provider outage does not produce a user-visible error when at least one other healthy provider is available and the retry budget is not exhausted.
- Adding a new provider requires only implementing the `Provider` interface and registering it in configuration — no changes to middleware layers.

---

## Scope Boundaries

- Redis-backed distributed rate limiting (single instance confirmed; in-memory is sufficient)
- ClickHouse for observability storage (Postgres JSONB is adequate at team scale)
- Streaming / SSE responses (deferred to v2)
- Semantic caching, prompt versioning, fine-tuning, multi-modal inputs (spec's own v1 exclusions)
- External dashboard or UI for cost reports (Postgres queried directly)
- OAuth, JWT, or any auth beyond opaque API key validation
- Dynamic provider priority adjustment at runtime
- Self-service tenant key issuance (keys provisioned out-of-band by the operator)

---

## Key Decisions

- **Single-instance, no Redis:** Confirmed deployment model. In-memory token buckets are correct; the Redis path in the original spec is eliminated rather than deferred.
- **Postgres JSONB for observability:** Appropriate for team-scale query volumes. ClickHouse is a future option if row counts grow to warrant it.
- **Cost from response tokens, not pre-request estimation:** More accurate and simpler. The rate limiter's pre-request token weighting and the observability layer's cost calculation are solving distinct problems with different inputs.
- **Streaming deferred to v2:** Reduces interface surface while the core pipeline is validated. The `Provider` interface's `Stream` method can be stubbed and remain unexported in v1.

---

## Dependencies / Assumptions

- OpenAI, Anthropic, and Gemini are external services with their own upstream rate limits; Ollama runs as a local process accessible on the same network.
- Circuit breaker thresholds (failure count, window duration, reset interval) are operator-provided at startup — no runtime admin API.
- Tenant API keys are provisioned manually by the operator (no self-service issuance in v1).
- Provider cost-per-token rates are loaded from a config file at gateway startup. Rates require a restart (not a recompile) to update.

---

## Outstanding Questions

### Resolve Before Planning

*(none)*

### Deferred to Planning

- **[Affects R6][Technical]** What does `IsHealthy()` do for each provider — is it purely derived from circuit breaker state, or does it include an active periodic health-check ping to the provider endpoint?
- **[Affects R8][Technical]** How is the pre-request token estimate computed for rate limiting weight — character heuristic, tiktoken-style count, or provider-specific estimation?
