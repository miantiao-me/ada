package ada

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

func responseUsage(res wire.Response) wire.Object {
	usage := wire.Object{
		"input_tokens": res.InputTokens, "output_tokens": res.OutputTokens,
		"cache_read_input_tokens": res.CacheRead, "cache_creation_input_tokens": res.CacheWrite,
	}
	if res.Cost > 0 {
		usage["cost_usd"] = res.Cost
	}
	return usage
}

// Reviews and plugin requests count toward the turn without producing a chat message.
func (k *Kernel) recordModelUsage(ctx context.Context, s Scope, role string, res wire.Response) {
	if s.state == nil {
		return
	}
	s.addResponseUsage(res)
	k.saveModelUsage(ctx, s, role, res)
}

func (k *Kernel) saveModelUsage(ctx context.Context, s Scope, role string, res wire.Response) {
	if s.Session.ID == "" || s.replay || k.llm.mock != nil || res.InputTokens == 0 && res.OutputTokens == 0 && res.Cost == 0 {
		return
	}
	payload := wire.Object{
		"role": role, "model": res.Model, "src": res.Source,
		"message_id": newStoredID("m"), "usage": responseUsage(res),
	}
	if _, err := k.Store.Append(context.WithoutCancel(ctx), s.Session.ID, "model_usage", payload, res.InputTokens, res.OutputTokens, false); err != nil {
		s.Update(Update{Kind: "notice", Text: "Could not save model usage: " + err.Error()})
	}
}

// Persist the full reply for replay, but dispatch only calls after the last fallback.
func (k *Kernel) recordAssistant(ctx context.Context, s Scope, res wire.Response, step modelStep, r *Result) (string, []wire.Block, error) {
	s.addResponseUsage(res)
	r.Stop = res.Stop
	k.lifecycle(ctx, s, "after_model", wire.Object{"model": s.Config.Model, "stop": res.Stop, "tokens_in": res.InputTokens, "tokens_out": res.OutputTokens, "cost_usd": res.Cost})
	messageID := step.messageID
	var parts []string
	for i := range res.Content {
		b := &res.Content[i]
		switch b.Type {
		case "text":
			b.Text = s.redact(b.Text)
			parts = append(parts, b.Text)
		case "tool_use":
			if b.ID == "" {
				b.ID = NewID("call")
			}
		}
	}
	full := strings.Join(parts, "")
	if text := strings.TrimSpace(full); text != "" {
		r.Text = text
		if !step.structured && len(parts) > 1 {
			r.Text = strings.TrimSpace(strings.Join(parts, "\n"))
		}
	}
	if res.Content == nil {
		res.Content = []wire.Block{}
	}
	payload := wire.Object{
		"content": res.Content, "stop_reason": res.Stop, "model": res.Model, "src": cmp.Or(res.Source, "ada|"+s.Config.Model),
		"id": s.redact(res.ID), "message_id": messageID, "usage": responseUsage(res),
	}
	if s.task != nil {
		payload["budget"] = s.task.snapshot()
	}
	var calls []wire.Block
	ids := map[string]string{}
	for _, b := range effectiveContent(res.Content) {
		if b.Type != "tool_use" {
			continue
		}
		if b.ExecutionID == "" {
			b.ExecutionID = messageID + "." + b.ID
		}
		ids[b.ID] = b.ExecutionID
		calls = append(calls, b)
	}
	if len(ids) > 0 {
		payload["executions"] = ids
	}
	// Keep task-specific routing separate from the model restored on session resume.
	if s.sessionModel != "" && s.sessionModel != s.Config.Model {
		payload["session_model"] = s.sessionModel
		payload["selected_model"] = s.Config.Model
		payload["route_reason"] = s.routeReason
	}
	if len(res.InvalidInputs) != 0 {
		invalidInputs := make(map[string]string, len(res.InvalidInputs))
		for id, raw := range res.InvalidInputs {
			invalidInputs[id] = s.redact(raw)
		}
		payload["invalid_inputs"] = invalidInputs
	}
	_, err := k.Store.Append(context.WithoutCancel(ctx), s.Session.ID, "assistant", payload, res.InputTokens, res.OutputTokens, false)
	return full, calls, err
}

const maxOutputCutoffs = 3

// The adjusted token and effort limits survive a successful continuation.
type outputRecovery struct {
	clipped   int
	maxTokens int
	effort    string
}

func (o *outputRecovery) continueAfterCutoff(s Scope, model ModelSpec, requested int, hasCalls, hasText bool) string {
	o.clipped++
	limit := model.outputLimit(requested)
	notice := fmt.Sprintf("the response hit the output limit (%d tokens)", limit)
	if o.clipped >= maxOutputCutoffs {
		notice += "; stopping"
	} else {
		notice += "; asking the model to continue"
	}
	s.Update(Update{Kind: "notice", Text: notice})
	if o.maxTokens == 0 && model.MaxOutput > limit {
		o.maxTokens = model.MaxOutput
	}
	switch {
	case hasCalls:
		return "Your previous response reached the output token limit in the middle of a tool call, so none of its tool calls ran. Re-issue them in smaller steps: split large file contents across several write or edit calls."
	case hasText:
		return "Your previous response was cut off by the output token limit. Continue exactly where it stopped, without repeating what you already wrote."
	default:
		if i := slices.Index(effortLevels, o.effort); model.Reasoning && i > 2 {
			o.effort = effortLevels[i-1]
		}
		return "Your previous response reached the output token limit while still reasoning, before any answer or tool call. Reason less and take one small, concrete step now."
	}
}

type toolSkipReason string

const (
	skipBudget      toolSkipReason = "budget"
	skipStuck       toolSkipReason = "stuck"
	skipStepLimit   toolSkipReason = "max_steps"
	skipOutputLimit toolSkipReason = "max_tokens"
	skipCancelled   toolSkipReason = "cancelled"
	skipSteering    toolSkipReason = "steer"
)

func (reason toolSkipReason) message() string {
	switch reason {
	case skipOutputLimit:
		return "not executed: the response reached the output token limit before this tool call was complete. Re-issue it; split large content across several smaller calls."
	case skipCancelled:
		return "not executed: the turn was cancelled"
	case skipSteering:
		return "Not executed. The user sent new instructions. Reconsider the plan first."
	case skipStepLimit:
		return "not executed: the step budget is used up. Report now without tools."
	default:
		return "not executed: no more tool calls are allowed in this turn. Report now without tools."
	}
}

func (k *Kernel) recordSkippedCalls(ctx context.Context, s Scope, calls []wire.Block, invalid map[string]string, reason toolSkipReason) error {
	for _, call := range calls {
		result := toolRejected(reason.message())
		if raw, malformed := invalid[call.ID]; malformed {
			result = invalidToolInput(len(raw))
		}
		output := k.prepareToolResult(s, call, result)
		if err := output.record(ctx, k, s, call); err != nil {
			return err
		}
	}
	return nil
}
