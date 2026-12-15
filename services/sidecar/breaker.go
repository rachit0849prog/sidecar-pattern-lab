package main

import (
	"errors"
	"sync"
	"time"
)

// BreakerState is one of the three states of the circuit breaker.
type BreakerState int

const (
	// StateClosed lets every request through; failures are counted.
	StateClosed BreakerState = iota
	// StateHalfOpen lets a limited number of probe requests through to find
	// out whether the upstream has recovered.
	StateHalfOpen
	// StateOpen rejects requests immediately, without touching the upstream.
	StateOpen
)

func (s BreakerState) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateHalfOpen:
		return "half_open"
	case StateOpen:
		return "open"
	default:
		return "unknown"
	}
}

// ErrBreakerOpen is returned instead of calling the upstream while the circuit
// is open. Failing immediately is the entire point: a struggling service is
// given room to recover instead of being hammered by every client retry.
var ErrBreakerOpen = errors.New("circuit breaker is open")

// Breaker is a standard three-state circuit breaker.
//
//	closed --(threshold consecutive failures)--> open
//	open   --(cooldown elapsed)--------------->  half-open
//	half-open --(probes consecutive successes)-> closed
//	half-open --(single failure)--------------> open
type Breaker struct {
	threshold int
	cooldown  time.Duration
	probes    int
	now       func() time.Time

	// onTransition is called for every state change, outside the lock, so the
	// sidecar can log it and update the Prometheus gauge.
	onTransition func(from, to BreakerState)

	mu                  sync.Mutex
	state               BreakerState
	consecutiveFailures int
	halfOpenSuccesses   int
	halfOpenInflight    int
	openedAt            time.Time
}

// NewBreaker creates a closed breaker.
func NewBreaker(threshold int, cooldown time.Duration, probes int) *Breaker {
	return &Breaker{
		threshold: threshold,
		cooldown:  cooldown,
		probes:    probes,
		now:       time.Now,
		state:     StateClosed,
	}
}

// State reports the current state.
func (b *Breaker) State() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Allow reports whether a request may be forwarded upstream right now.
// Every Allow that returns true must be followed by exactly one Success or
// Failure call, otherwise half-open probe accounting leaks.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	allowed := false
	changed := false
	var from, to BreakerState

	switch b.state {
	case StateClosed:
		allowed = true

	case StateOpen:
		if b.now().Sub(b.openedAt) >= b.cooldown {
			// Cooldown elapsed: move to half-open and send a probe.
			from, to, changed = StateOpen, StateHalfOpen, true
			b.state = StateHalfOpen
			b.halfOpenSuccesses = 0
			b.halfOpenInflight = 1
			allowed = true
		}

	case StateHalfOpen:
		if b.halfOpenInflight < b.probes {
			b.halfOpenInflight++
			allowed = true
		}
	}
	b.mu.Unlock()

	if changed {
		b.fireTransition(from, to)
	}
	return allowed
}

// Success records a successful upstream call.
func (b *Breaker) Success() {
	b.mu.Lock()
	var from, to BreakerState
	changed := false

	switch b.state {
	case StateClosed:
		b.consecutiveFailures = 0
	case StateHalfOpen:
		if b.halfOpenInflight > 0 {
			b.halfOpenInflight--
		}
		b.halfOpenSuccesses++
		if b.halfOpenSuccesses >= b.probes {
			from, to, changed = StateHalfOpen, StateClosed, true
			b.state = StateClosed
			b.consecutiveFailures = 0
			b.halfOpenSuccesses = 0
			b.halfOpenInflight = 0
		}
	case StateOpen:
		// A late response from before the circuit opened; ignore it.
	}
	b.mu.Unlock()

	if changed {
		b.fireTransition(from, to)
	}
}

// Failure records a failed upstream call.
func (b *Breaker) Failure() {
	b.mu.Lock()
	var from, to BreakerState
	changed := false

	switch b.state {
	case StateClosed:
		b.consecutiveFailures++
		if b.consecutiveFailures >= b.threshold {
			from, to, changed = StateClosed, StateOpen, true
			b.state = StateOpen
			b.openedAt = b.now()
		}
	case StateHalfOpen:
		if b.halfOpenInflight > 0 {
			b.halfOpenInflight--
		}
		from, to, changed = StateHalfOpen, StateOpen, true
		b.state = StateOpen
		b.openedAt = b.now()
		b.halfOpenSuccesses = 0
		b.halfOpenInflight = 0
	case StateOpen:
		b.openedAt = b.now()
	}
	b.mu.Unlock()

	if changed {
		b.fireTransition(from, to)
	}
}

func (b *Breaker) fireTransition(from, to BreakerState) {
	if b.onTransition != nil {
		b.onTransition(from, to)
	}
}
