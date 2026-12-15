package main

import (
	"testing"
	"time"
)

// fakeClock lets the breaker tests advance time without sleeping.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestBreakerOpensAfterThresholdFailures(t *testing.T) {
	b := NewBreaker(3, time.Second, 1)

	for i := 0; i < 2; i++ {
		if !b.Allow() {
			t.Fatalf("attempt %d: breaker should still be closed", i)
		}
		b.Failure()
	}
	if got := b.State(); got != StateClosed {
		t.Fatalf("after 2 failures state = %v, want closed", got)
	}

	if !b.Allow() {
		t.Fatal("third attempt should be allowed while still closed")
	}
	b.Failure()

	if got := b.State(); got != StateOpen {
		t.Fatalf("after 3 failures state = %v, want open", got)
	}
	if b.Allow() {
		t.Fatal("an open breaker must reject requests")
	}
}

func TestBreakerSuccessResetsFailureStreak(t *testing.T) {
	b := NewBreaker(3, time.Second, 1)

	b.Allow()
	b.Failure()
	b.Allow()
	b.Failure()
	b.Allow()
	b.Success() // streak broken

	b.Allow()
	b.Failure()
	if got := b.State(); got != StateClosed {
		t.Fatalf("state = %v, want closed: a success must reset the streak", got)
	}
}

func TestBreakerHalfOpenRecoversToClosed(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	b := NewBreaker(1, 10*time.Second, 2)
	b.now = clock.now

	b.Allow()
	b.Failure()
	if b.State() != StateOpen {
		t.Fatalf("state = %v, want open", b.State())
	}

	// Still inside the cooldown window.
	clock.advance(9 * time.Second)
	if b.Allow() {
		t.Fatal("breaker must stay open during cooldown")
	}

	// Cooldown elapsed: the first call probes.
	clock.advance(2 * time.Second)
	if !b.Allow() {
		t.Fatal("breaker should allow a probe after cooldown")
	}
	if got := b.State(); got != StateHalfOpen {
		t.Fatalf("state = %v, want half_open", got)
	}
	b.Success()

	if !b.Allow() {
		t.Fatal("second probe should be allowed")
	}
	b.Success()

	if got := b.State(); got != StateClosed {
		t.Fatalf("state = %v, want closed after %d successful probes", got, 2)
	}
}

func TestBreakerHalfOpenReopensOnSingleFailure(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	b := NewBreaker(1, time.Second, 3)
	b.now = clock.now

	b.Allow()
	b.Failure()
	clock.advance(2 * time.Second)

	if !b.Allow() {
		t.Fatal("probe should be allowed after cooldown")
	}
	b.Failure()

	if got := b.State(); got != StateOpen {
		t.Fatalf("state = %v, want open again", got)
	}
}

func TestBreakerHalfOpenLimitsConcurrentProbes(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1700000000, 0)}
	b := NewBreaker(1, time.Second, 2)
	b.now = clock.now

	b.Allow()
	b.Failure()
	clock.advance(2 * time.Second)

	if !b.Allow() {
		t.Fatal("first probe should be allowed")
	}
	if !b.Allow() {
		t.Fatal("second probe should be allowed")
	}
	if b.Allow() {
		t.Fatal("a third concurrent probe must be rejected in half-open")
	}
}

func TestBreakerReportsTransitions(t *testing.T) {
	var seen []string
	b := NewBreaker(1, time.Millisecond, 1)
	b.onTransition = func(from, to BreakerState) {
		seen = append(seen, from.String()+"->"+to.String())
	}

	b.Allow()
	b.Failure()
	time.Sleep(5 * time.Millisecond)
	b.Allow()
	b.Success()

	want := []string{"closed->open", "open->half_open", "half_open->closed"}
	if len(seen) != len(want) {
		t.Fatalf("transitions = %v, want %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("transition %d = %q, want %q", i, seen[i], want[i])
		}
	}
}
