// The breaker-level cases of the imported replication engine (cmd/file/replication internal/domain/circuit_test.go); the
// pipeline cases there drive the legacy engine and are covered by the canonical engine's tests.
package app

import (
	"testing"
	"time"
)

func TestCircuitBreaker(t *testing.T) {
	cb := NewCircuitBreaker(3, 30*time.Millisecond)
	if cb.Open("x") {
		t.Fatal("a fresh circuit must be closed")
	}
	cb.Record("x", false)
	cb.Record("x", false)
	if cb.Open("x") {
		t.Fatal("under threshold must stay closed")
	}
	cb.Record("x", false) // 3rd consecutive failure trips it
	if !cb.Open("x") || cb.OpenCount() != 1 {
		t.Fatalf("at threshold must open (OpenCount=%d)", cb.OpenCount())
	}
	if !cb.Open("x") {
		t.Fatal("still cooling down must be open")
	}
	// After the cooldown it half-opens: exactly ONE caller probes (false), others reserved.
	time.Sleep(50 * time.Millisecond)
	first, second := cb.Open("x"), cb.Open("x")
	if first || !second {
		t.Fatalf("half-open must let ONE probe through (first=%v second=%v)", first, second)
	}
	cb.Record("x", true) // a successful probe closes the circuit
	if cb.Open("x") || cb.OpenCount() != 0 {
		t.Fatalf("a successful probe must close the circuit (OpenCount=%d)", cb.OpenCount())
	}
}

// TestCircuitBreakerFlakyTarget: a flaky-but-mostly-down target (fail 4 / succeed 1)
// never has `threshold` CONSECUTIVE failures, yet must still trip on the failure RATE —
// the old consecutive-count breaker let it evade isolation and dead-letter the corpus.
func TestCircuitBreakerFlakyTarget(t *testing.T) {
	cb := NewCircuitBreaker(5, time.Minute) // window = 10
	// Feed the flaky pattern one outcome at a time, stopping once it trips — modelling the
	// pipeline skipping a down target (pendingTargets). The success every 5th outcome resets
	// a CONSECUTIVE counter, so the old breaker would never trip; the windowed one does.
	flaky := []bool{false, false, false, false, true}
	for i := 0; i < 30 && !cb.Down("t"); i++ {
		cb.Record("t", flaky[i%len(flaky)])
	}
	if !cb.Down("t") {
		t.Fatal("a flaky-mostly-down target (80% failure) must trip on the failure rate, not evade isolation")
	}
	// A genuinely healthy target (occasional single blip) must NOT trip.
	cb2 := NewCircuitBreaker(5, time.Minute)
	for i := 0; i < 40; i++ {
		ok := i%20 != 0 // one blip every 20
		cb2.Record("h", ok)
	}
	if cb2.Down("h") {
		t.Fatal("a healthy target with rare blips must not trip")
	}
}
