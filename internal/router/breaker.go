package router

import (
	"sync/atomic"
	"time"
)

const (
	stateClosed   int32 = 0
	stateOpen     int32 = 1
	stateHalfOpen int32 = 2
)

// Breaker is a lock-free three-state circuit breaker per provider.
// State transitions use typed atomics; exactly one probe is allowed in half-open.
type Breaker struct {
	state         atomic.Int32
	failures      atomic.Int64
	openedAt      atomic.Int64 // Unix nanoseconds when opened
	probeInFlight atomic.Bool

	failureThreshold int64
	openTimeout      time.Duration
}

func NewBreaker(failureThreshold int, openTimeout time.Duration) *Breaker {
	b := &Breaker{
		failureThreshold: int64(failureThreshold),
		openTimeout:      openTimeout,
	}
	return b
}

// State returns the current state constant (0=closed, 1=open, 2=half-open).
func (b *Breaker) State() int32 { return b.state.Load() }

// Allow reports whether a request should be forwarded to the provider.
// In half-open state, only the first concurrent caller gets true.
func (b *Breaker) Allow() bool {
	switch b.state.Load() {
	case stateClosed:
		return true
	case stateOpen:
		elapsed := time.Duration(time.Now().UnixNano() - b.openedAt.Load())
		if elapsed < b.openTimeout {
			return false
		}
		// Transition to half-open.
		if b.state.CompareAndSwap(stateOpen, stateHalfOpen) {
			b.probeInFlight.Store(false)
		}
		fallthrough
	case stateHalfOpen:
		// Exactly one probe allowed.
		return b.probeInFlight.CompareAndSwap(false, true)
	}
	return false
}

// RecordSuccess resets the breaker to closed on a successful response.
func (b *Breaker) RecordSuccess() {
	b.failures.Store(0)
	b.probeInFlight.Store(false)
	b.state.Store(stateClosed)
}

// RecordFailure increments the failure counter and opens the breaker when
// the threshold is reached.
func (b *Breaker) RecordFailure() {
	b.probeInFlight.Store(false)
	if b.failures.Add(1) >= b.failureThreshold {
		if b.state.CompareAndSwap(stateClosed, stateOpen) ||
			b.state.CompareAndSwap(stateHalfOpen, stateOpen) {
			b.openedAt.Store(time.Now().UnixNano())
		}
	}
}
