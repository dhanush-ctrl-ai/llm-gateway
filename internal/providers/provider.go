package providers

import (
	"context"
	"fmt"
)

// Message is a single chat turn.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Request is the gateway-internal representation of a chat completion request.
type Request struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Temperature float64   `json:"temperature,omitempty"`
	// Stream is always false in v1; field kept for future use.
	Stream   bool   `json:"stream,omitempty"`
	TenantID string `json:"-"`
}

// Response is the gateway-internal representation of a successful completion.
type Response struct {
	Content      string `json:"content"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
	ProviderUsed string `json:"provider_used"`
	LatencyMs    int64  `json:"latency_ms"`
	Retries      int    `json:"retries"`
}

// ProviderError carries the HTTP status code returned by a provider so the
// retry/circuit-breaker layer can inspect it without string matching.
type ProviderError struct {
	StatusCode int
	Message    string
}

func (e *ProviderError) Error() string {
	return fmt.Sprintf("provider error %d: %s", e.StatusCode, e.Message)
}

// Provider is the extension point for adding new LLM backends.
// Implementing this interface and registering the provider in config is all
// that is required to add a new provider — no changes to middleware layers.
type Provider interface {
	Complete(ctx context.Context, req *Request) (*Response, error)
	Name() string
	IsHealthy() bool
}
