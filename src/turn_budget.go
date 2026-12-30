package ada

import (
	"context"
	"fmt"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func (s Scope) initTaskBudget(task TaskOptions, claim *recoveryClaim) {
	if s.task == nil {
		return
	}
	if s.Depth == 0 && !s.reportTurn {
		s.task.options = task
		if task.BudgetUSD > 0 {
			s.task.options.BudgetUSD = tighter(task.BudgetUSD, s.Config.BudgetUSD)
		}
		if task.TimeoutMS > 0 {
			s.task.deadline = time.Now().Add(time.Duration(task.TimeoutMS) * time.Millisecond)
		}
	}
	if claim != nil {
		b := claim.budget
		s.task.tokens, s.task.tools, s.task.steps, s.task.cost = b.Tokens, b.Tools, b.Steps, b.Cost
		if !b.Deadline.IsZero() && (s.task.deadline.IsZero() || b.Deadline.Before(s.task.deadline)) {
			s.task.deadline = b.Deadline
		}
	}
}

type turnBudget struct {
	maxSteps, limit int
	started         time.Time
	warnedCost      bool
	warnTimeAt      time.Duration
	finalReason     toolSkipReason
}

func newTurnBudget(s Scope, claim *recoveryClaim, started time.Time) turnBudget {
	maxSteps := max(s.Config.MaxSteps, 1)
	if claim != nil {
		maxSteps -= claim.budget.Steps
	}
	// A child gets one last request to report without tools.
	limit := maxSteps
	if s.turnDepth() > 0 {
		limit++
	}
	b := turnBudget{maxSteps: maxSteps, limit: limit, started: started}
	if !s.replay && s.task != nil && !s.task.deadline.IsZero() {
		b.warnTimeAt = time.Duration(s.task.options.TimeoutMS) * (3 * time.Millisecond / 10)
	}
	return b
}

// Use the shared deadline even on the first step after a wait or delegation.
// A long request can cross both thresholds. Only send the more urgent note.
func (b *turnBudget) timeNote(task *taskRun) string {
	if b.warnTimeAt == 0 {
		return ""
	}
	left := time.Until(task.deadline)
	if left < time.Millisecond || left > b.warnTimeAt {
		return ""
	}
	urgentAt := time.Duration(task.options.TimeoutMS) * (time.Millisecond / 10)
	advice := "Prioritize a working deliverable and leave time to verify it."
	if left <= urgentAt {
		b.warnTimeAt = 0
		advice = "Save the best result, run essential checks and report anything unfinished."
	} else {
		b.warnTimeAt = urgentAt
	}
	return fmt.Sprintf("Time budget: %s remaining. %s", shortDuration(int(left.Milliseconds())), advice)
}

func (k *Kernel) addTurnNote(ctx context.Context, session, note string) error {
	text := "<harness-note>\n" + note + "\n</harness-note>"
	_, err := k.Store.Append(ctx, session, "context", turnContext{Text: text, Source: "harness"}, 0, 0, false)
	return err
}

func (b *turnBudget) beginStep(ctx context.Context, k *Kernel, s Scope, r *Result, step int) (bool, error) {
	budget := s.Config.BudgetUSD
	var cost float64
	if budget > 0 {
		cost = s.budgetCost()
		if cost >= budget {
			r.Stop, r.IsError, r.Error = "budget", true, "the cost budget (budget_usd) is used up"
			stepLimit := b.maxSteps
			if b.finalReason != "" {
				stepLimit = b.limit
			}
			r.Steps = min(step+1, stepLimit)
			s.Update(Update{Kind: "notice", Text: fmt.Sprintf("cost budget reached ($%s of $%s); stopping", FormatDecimal(cost, 2), FormatDecimal(budget, 2))})
			return false, nil
		}
	}
	if step == b.limit || !s.task.reserveStep() {
		r.Stop = "max_steps"
		return false, nil
	}
	r.Steps = step + 1
	if step == b.maxSteps {
		if b.finalReason != "" {
			r.Stop = string(b.finalReason)
			return false, nil
		}
		b.finalReason = skipStepLimit
		text := "Step budget reached. Do not call any more tools. Write your final report now: what you found, what you changed, and what is unfinished."
		if _, err := k.Store.Append(ctx, s.Session.ID, "steer", wire.Object{"text": text}, 0, 0, false); err != nil {
			return false, err
		}
	}
	if b.finalReason != "" {
		return true, nil
	}
	if note := b.timeNote(s.task); note != "" {
		if err := k.addTurnNote(ctx, s.Session.ID, note); err != nil {
			return false, err
		}
	}
	remaining := b.maxSteps - step
	warnSteps := remaining == min(max(1, b.maxSteps/5), 10)
	warnCost := !b.warnedCost && budget > 0 && cost >= budget*0.8
	if step > 0 && (warnSteps || warnCost) {
		elapsed := 0
		if !s.replay {
			elapsed = int(time.Since(b.started).Milliseconds())
		}
		if warnSteps {
			note := fmt.Sprintf("Step %d of %d (%d remaining including this step, %s elapsed). Plan to finish and verify your work before the step limit.", step+1, b.maxSteps, remaining, shortDuration(elapsed))
			if err := k.addTurnNote(ctx, s.Session.ID, note); err != nil {
				return false, err
			}
		}
		if warnCost {
			b.warnedCost = true
			note := fmt.Sprintf("Cost budget: $%s of $%s used (%s elapsed). Wrap up and verify your work before the limit is reached.", FormatDecimal(cost, 2), FormatDecimal(budget, 2), shortDuration(elapsed))
			if err := k.addTurnNote(ctx, s.Session.ID, note); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}
