package kernel

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestTurn(t *testing.T) {
	var history []string
	turn := Turn[string]{
		Generate: func(ctx context.Context, step int) (Step[string], error) {
			switch step {
			case 0:
				return Step[string]{Next: Generate}, nil
			case 1:
				return Step[string]{Next: Execute, Calls: []string{"a", "b"}}, nil
			}
			if !slices.Equal(history, []string{"a", "b"}) {
				t.Fatalf("next model request saw %v", history)
			}
			return Step[string]{Next: Finish}, nil
		},
		Execute: func(ctx context.Context, calls []string) (Action, error) {
			history = append(history, calls...)
			return Generate, nil
		},
	}
	if err := turn.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCancellationBeforeTools(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var recorded []int
	turn := Turn[int]{
		CancelPending: func(ctx context.Context, calls []int) error {
			recorded = calls
			return ctx.Err()
		},
		Generate: func(context.Context, int) (Step[int], error) {
			cancel()
			return Step[int]{Next: Execute, Calls: []int{1}}, nil
		},
		Execute: func(context.Context, []int) (Action, error) { t.Fatal("cancelled call executed"); return Finish, nil },
	}
	if err := turn.Run(ctx); !errors.Is(err, context.Canceled) || !slices.Equal(recorded, []int{1}) {
		t.Fatalf("cancelled turn recorded %v, error %v", recorded, err)
	}
}
