package observe

import "context"

// RequestLog captures every field written to persistent storage after a
// gateway request completes.
type RequestLog struct {
	TraceID      string  `json:"trace_id"`
	TenantID     string  `json:"tenant_id"`
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"`
	LatencyMs    int64   `json:"latency_ms"`
	Retries      int     `json:"retries"`
	Error        string  `json:"error,omitempty"`
}

// Writer accepts log entries and persists them asynchronously.
type Writer struct {
	ch     chan RequestLog
	done   chan struct{}
	store  Store
}

// Store is the persistence backend (Postgres in production, swappable in tests).
type Store interface {
	Insert(ctx context.Context, entry RequestLog) error
}

// NewWriter creates a Writer with a bounded channel and starts N worker goroutines
// that drain it into the provided store.
func NewWriter(store Store, bufSize, workers int) *Writer {
	w := &Writer{
		ch:    make(chan RequestLog, bufSize),
		done:  make(chan struct{}),
		store: store,
	}
	for range workers {
		go w.run()
	}
	return w
}

// Log enqueues an entry for async persistence. If the channel is full the
// entry is dropped (non-blocking) to avoid stalling request goroutines.
func (w *Writer) Log(entry RequestLog) {
	select {
	case w.ch <- entry:
	default:
	}
}

// Close drains the channel and waits for all workers to finish.
func (w *Writer) Close() {
	close(w.ch)
	// Wait for all workers to exit.
	for range cap(w.done) {
		<-w.done
	}
}

func (w *Writer) run() {
	defer func() { w.done <- struct{}{} }()
	for entry := range w.ch {
		_ = w.store.Insert(context.Background(), entry)
	}
}
