// Package kernel drives Ada turns without a storage backend, JS engine or model SDK.
package kernel

import (
	"context"
	"errors"
)

type Action uint8

const (
	Finish Action = iota
	Generate
	Execute
)

// Step carries one complete batch. An incomplete stream must never dispatch tools.
type Step[T any] struct {
	Next  Action
	Calls []T
}

// Turn has no process-wide state. The host owns the transcript and commits results
// before Execute returns. Generate can request another step after steering or a pause.
type Turn[T any] struct {
	CancelPending func(context.Context, []T) error
	Generate      func(context.Context, int) (Step[T], error)
	Execute       func(context.Context, []T) (Action, error)
}

func (turn Turn[T]) Run(ctx context.Context) error {
	if turn.Generate == nil {
		return errors.New("model unavailable")
	}
	next := Generate
	for index := 0; next != Finish; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		step, err := turn.Generate(ctx, index)
		if err != nil {
			return err
		}
		next = step.Next
		if next == Execute {
			if len(step.Calls) == 0 || turn.Execute == nil {
				return errors.New("invalid tool batch")
			}
			if err := ctx.Err(); err != nil {
				if turn.CancelPending != nil {
					if recordErr := turn.CancelPending(context.WithoutCancel(ctx), step.Calls); recordErr != nil {
						return recordErr
					}
				}
				return err
			}
			next, err = turn.Execute(ctx, step.Calls)
			if err != nil {
				return err
			}
		}
		if next != Generate && next != Finish {
			return errors.New("invalid turn transition")
		}
	}
	return nil
}
