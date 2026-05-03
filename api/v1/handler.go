package v1

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/dhanushb/llm-gateway/internal/config"
	"github.com/dhanushb/llm-gateway/internal/middleware"
	"github.com/dhanushb/llm-gateway/internal/observe"
	"github.com/dhanushb/llm-gateway/internal/providers"
	"github.com/dhanushb/llm-gateway/internal/router"
)

// CompletionRequest is the JSON body accepted by POST /v1/complete.
type CompletionRequest struct {
	Model       string             `json:"model"`
	Messages    []providers.Message `json:"messages"`
	MaxTokens   int                `json:"max_tokens,omitempty"`
	Temperature float64            `json:"temperature,omitempty"`
}

// CompletionResponse is returned on success.
type CompletionResponse struct {
	Content      string `json:"content"`
	Provider     string `json:"provider"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
	LatencyMs    int64  `json:"latency_ms"`
	Retries      int    `json:"retries"`
}

// Handler holds shared dependencies for HTTP handlers.
type Handler struct {
	selector *router.Selector
	writer   *observe.Writer
	cfg      *config.Config
}

func NewHandler(sel *router.Selector, w *observe.Writer, cfg *config.Config) *Handler {
	return &Handler{selector: sel, writer: w, cfg: cfg}
}

// Health handles GET /healthz.
func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{Status: "ok"})
}

// Complete handles POST /v1/complete.
func (h *Handler) Complete(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.TenantIDFromContext(r.Context())

	var req CompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}
	if req.Model == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "model is required"})
		return
	}
	if len(req.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "messages must not be empty"})
		return
	}

	provReq := &providers.Request{
		Model:       req.Model,
		Messages:    req.Messages,
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
		TenantID:    tenantID,
	}

	start := time.Now()
	resp, err := h.selector.Complete(r.Context(), provReq)

	entry := observe.RequestLog{
		TraceID:  r.Header.Get("X-Trace-Id"),
		TenantID: tenantID,
		Model:    req.Model,
	}

	if err != nil {
		entry.Error = err.Error()
		entry.LatencyMs = time.Since(start).Milliseconds()
		h.writer.Log(entry)

		status := http.StatusServiceUnavailable
		writeJSON(w, status, ErrorResponse{Error: err.Error()})
		return
	}

	inputPer1k, outputPer1k := h.cfg.CostForModel(resp.ProviderUsed, req.Model)
	cost := (float64(resp.InputTokens)/1000)*inputPer1k +
		(float64(resp.OutputTokens)/1000)*outputPer1k

	entry.Provider = resp.ProviderUsed
	entry.InputTokens = resp.InputTokens
	entry.OutputTokens = resp.OutputTokens
	entry.CostUSD = cost
	entry.LatencyMs = resp.LatencyMs
	entry.Retries = resp.Retries
	h.writer.Log(entry)

	writeJSON(w, http.StatusOK, CompletionResponse{
		Content:      resp.Content,
		Provider:     resp.ProviderUsed,
		InputTokens:  resp.InputTokens,
		OutputTokens: resp.OutputTokens,
		LatencyMs:    resp.LatencyMs,
		Retries:      resp.Retries,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		// Headers already sent; nothing useful we can do.
		_ = fmt.Errorf("writeJSON: %w", err)
	}
}
