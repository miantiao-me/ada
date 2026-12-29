package kernel

import (
	"context"
	"slices"
	"testing"
)

func TestBatchSchedulesOnlyIndependentCalls(t *testing.T) {
	// read a, write a, read b, read a, invalid call
	batch := NewBatch(5, func(a, b int) bool { return a == 0 && b == 1 || a == 1 && b == 3 })
	batch.Complete(4)
	ready := func(want ...int) {
		t.Helper()
		if got := slices.Collect(batch.Ready); !slices.Equal(got, want) {
			t.Fatalf("ready = %v, want %v", got, want)
		}
	}
	ready(0, 2)
	batch.Complete(2)
	ready()
	batch.Complete(0)
	ready(1)
	batch.Complete(1)
	ready(3)
	batch.Complete(3)
	if batch.Pending() != 0 {
		t.Fatal("batch did not drain")
	}
}

func TestClaimsPreserveOrderWhileHooksResolve(t *testing.T) {
	claims := NewClaims(func(a, b string) bool { return a == b || a == "" || b == "" })
	claims.Reserve(0, "")
	claims.Reserve(1, "")
	claims.Reserve(2, "")
	unexpected := func() { t.Fatal("independent call blocked") }
	waits := 0
	if !claims.Acquire(t.Context(), 2, "file", func() {
		waits++
		switch waits {
		case 1:
			if !claims.Acquire(t.Context(), 0, "other", unexpected) {
				t.Fatal("failed to acquire an earlier call")
			}
		case 2:
			if !claims.Acquire(t.Context(), 1, "file", unexpected) {
				t.Fatal("failed to acquire the conflicting call")
			}
		case 3:
			claims.Release(1)
		default:
			t.Fatal("still blocked after the conflicting call finished")
		}
	}) || waits != 3 {
		t.Fatalf("successor waited %d times", waits)
	}
	claims.Release(2)
	claims.Release(0)
	claims.Reserve(3, "")
	claims.Release(3) // rejected by the hook
	if !claims.Acquire(t.Context(), 4, "file", unexpected) {
		t.Fatal("failed after rejected call")
	}
}

func TestChangedAccessCanWaitOrCancel(t *testing.T) {
	claims := NewClaims(func(a, b string) bool { return a == b })
	unexpected := func() { t.Fatal("unrelated calls blocked") }
	if !claims.Acquire(t.Context(), 0, "a", unexpected) || !claims.Acquire(t.Context(), 1, "b", unexpected) {
		t.Fatal("unexpected cancellation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if claims.Acquire(ctx, 2, "a", cancel) {
		t.Fatal("cancelled call acquired a claim")
	}
	if !claims.Acquire(t.Context(), 3, "b", func() { claims.Release(1) }) {
		t.Fatal("waiting call did not start after release")
	}
}
