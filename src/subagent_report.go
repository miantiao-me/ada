package ada

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"slices"
	"strings"

	"github.com/miantiao-me/ada/src/wire"
)

type queuedAgentReport struct {
	origin     *taskRun
	ticket     string
	spawnEvent string
	payload    wire.Object
	settled    chan struct{}
}

func (job *agentJob) reportResult(r Result, report string, elapsed int) ToolResult {
	usage, cost := r.Usage, r.Cost
	ok := slices.Contains([]string{"end_turn", "max_steps", "stop_sequence", "max_tokens"}, r.Stop)
	label := job.profile
	if job.background {
		label += " (background)"
	}
	stepLabel := "steps"
	if r.Steps == 1 {
		stepLabel = "step"
	}
	footer := fmt.Sprintf("[agent %s · %s · %d %s · %s · %s in (%s cached) / %s out · $%s · id %s]", label, r.Stop, r.Steps, stepLabel, shortDuration(elapsed), HumanTokens(usage.Input), HumanTokens(usage.CacheRead), HumanTokens(usage.Output), FormatDecimal(cost, 2), job.session)
	reportUsage := wire.Object{"steps": r.Steps, "tokens_in": usage.Input, "tokens_out": usage.Output, "cache_read": usage.CacheRead, "cost_usd": cost}
	return ToolResult{Content: Redact(report), IsError: !ok, Child: job.session, note: footer, source: "agent:" + job.profile, usage: reportUsage}
}

func (k *Kernel) publishAgentReport(s Scope, job *agentJob, report queuedAgentReport, replayDelivery *replayAgentReport, recorded bool) *reportAdmission {
	k.mu.Lock()
	defer k.mu.Unlock()
	s.activity.pending--
	if s.Depth == 0 && s.task != nil {
		s.task.background--
		report.origin = s.task
	}
	switch {
	case replayDelivery != nil:
		replayDelivery.report = report
		close(replayDelivery.ready)
	case recorded:
		// The recorded branch ended before this report was delivered.
		delete(k.agentJobs, job.session)
	default:
		job.state = agentReportPending
		s.activity.reports = append(s.activity.reports, report)
	}
	var admission *reportAdmission
	if !s.replay && len(k.agentQueue) != 0 {
		admission = newReportAdmission(true)
	}
	if k.advanceSessionLocked(s.Session.ID, admission) {
		return admission
	}
	return nil
}

func (k *Kernel) LastReport(id string) string {
	events, err := k.Store.Events(id, true)
	if err != nil {
		return ""
	}
	for _, event := range slices.Backward(events) {
		if event.Session != id {
			break
		}
		if event.Kind != "assistant" {
			continue
		}
		var payload wire.Object
		if !decodeStoredEvent(event.Payload, &payload) {
			continue
		}
		var texts []string
		for _, content := range wire.Arr(payload["content"]) {
			block := wire.Obj(content)
			if block["type"] == "text" {
				texts = append(texts, wire.Str(block["text"]))
			}
		}
		if text := strings.Trim(strings.Join(texts, "\n"), " \t\r\n"); text != "" {
			return text
		}
	}
	return ""
}

func validAgentReportJSON(text string) bool {
	text = strings.Trim(text, " \t\r\n")
	if strings.HasPrefix(text, "```") {
		if _, body, ok := strings.Cut(text, "\n"); ok {
			text = body
		}
		if end := strings.LastIndex(text, "```"); end >= 0 {
			text = text[:end]
		}
	}
	return ValidJSONDocument([]byte(text))
}

// An interactive session can have outstanding reports from several prompts.
func (a *sessionActivity) takeReports(task *taskRun) []queuedAgentReport {
	var ready, later []queuedAgentReport
	for _, report := range a.reports {
		if report.origin == nil || report.origin == task {
			ready = append(ready, report)
		} else {
			later = append(later, report)
		}
	}
	a.reports = later
	return ready
}

func (k *Kernel) deliverAgentReports(ctx context.Context, s Scope) error {
	k.mu.Lock()
	var reports []queuedAgentReport
	var completed []*taskRun
	if s.reportTurn {
		reports = s.activity.takeReports(s.task)
	} else {
		// An explicit follow-up can consume earlier reports without an automatic model turn.
		reports, s.activity.reports = s.activity.reports, nil
		for _, report := range reports {
			if t := report.origin; t != nil && t != s.task && t.background == 0 {
				completed = append(completed, t)
			}
		}
	}
	k.mu.Unlock()
	sortAgentReports(reports)
	if s.replay {
		for _, report := range k.llm.replay.dueReports(s.Session.ID, true) {
			if report.delivery == nil {
				reports = append(reports, queuedAgentReport{payload: report.payload})
				continue
			}
			if err := k.waitReplayAgentReport(ctx, s.Session.ID, report.delivery.ready); err != nil {
				return err
			}
			reports = append(reports, report.delivery.report)
		}
	}
	err := k.appendAgentReports(ctx, s.Session.ID, reports)
	for _, t := range completed {
		t.finish(Result{IsError: err != nil})
	}
	return err
}

// A report turn takes each batch exactly once, even if it pauses before its first request.
func (k *Kernel) flushReportBatch(ctx context.Context, session string, batch *[]queuedAgentReport) error {
	reports := *batch
	*batch = nil
	sortAgentReports(reports)
	return k.appendAgentReports(ctx, session, reports)
}

func sortAgentReports(reports []queuedAgentReport) {
	slices.SortStableFunc(reports, func(a, b queuedAgentReport) int {
		return strings.Compare(a.spawnEvent, b.spawnEvent)
	})
}

func (k *Kernel) appendAgentReports(ctx context.Context, session string, reports []queuedAgentReport) error {
	if len(reports) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	for i, report := range reports {
		var err error
		if report.ticket != "" {
			err = k.Store.deliverReport(ctx, session, report.ticket, report.payload)
		} else {
			_, err = k.Store.Append(ctx, session, "agent_report", report.payload, 0, 0, true)
		}
		if err != nil {
			k.settleAgentReports(session, reports, i)
			return err
		}
	}
	k.settleAgentReports(session, reports, len(reports))
	return nil
}

func (k *Kernel) settleAgentReports(session string, reports []queuedAgentReport, written int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	// Waiters belong to this attempt. A later prompt must not signal them again.
	for i := range reports {
		if done := reports[i].settled; done != nil {
			close(done)
			reports[i].settled = nil
		}
	}
	if written < len(reports) && k.llm.replay == nil && k.ctx.Err() == nil {
		// Do not start another automatic turn against a failing store.
		k.deferredReports[session] = append(k.deferredReports[session], reports[written:]...)
		reports = reports[:written]
	}
	k.forgetReportsLocked(reports)
}

func (k *Kernel) waitReplayAgentReport(ctx context.Context, parent string, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	default:
	}
	k.mu.Lock()
	if job := k.agentJobs[parent]; job != nil && job.state == agentRunning {
		// The recorded report can be due while its child is queued behind this parent.
		k.agentLimit++
		k.scheduleAgentsLocked(nil, nil)
		defer func() {
			k.mu.Lock()
			k.agentLimit--
			k.mu.Unlock()
		}()
	}
	k.mu.Unlock()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (k *Kernel) forgetReportsLocked(reports []queuedAgentReport) {
	for _, report := range reports {
		delete(k.agentJobs, cmp.Or(wire.Str(report.payload["agent_id"]), wire.Str(report.payload["child"])))
	}
}

func reportPreviewBytes(events []Event, window int) int {
	count := 0
	for _, e := range events {
		if e.Kind == "assistant" {
			break
		}
		if e.Kind == "agent_report" {
			count++
		}
	}
	return max(160, previewBytes(window, count))
}

func agentReportBlock(report wire.Object, eventID string, budget int) wire.Block {
	attribute := func(key string) string { return html.EscapeString(wire.Str(report[key])) }
	id := attribute("agent_id")
	if id == "" {
		id = attribute("child")
	}
	agent := attribute("agent")
	description := attribute("description")
	if n := utf8Cut(description, budget/5); budget > 0 && n < len(description) {
		description = description[:n] + "…"
	}
	header := fmt.Sprintf("<agent-report id=\"%s\" agent=\"%s\" status=\"%s\" description=\"%s\">\n",
		id, agent, attribute("status"), description)
	body, footer := wire.Str(report["report"]), wire.Str(report["footer"])
	// Only shorten evidence the model can retrieve from this branch.
	limit := max(128, budget-len(header)-len(footer)-96)
	if budget > 0 && eventID != "" && len(body) > limit {
		hint := "\n[ada] Full report: history_search id=" + eventID
		body = truncateMiddle(body, max(64, limit-len(hint)-48))
		footer += hint
	}
	text := header + taint("agent:"+agent, body) + "\n" + footer + "\n</agent-report>"
	return wire.Block{Type: "text", Text: text}
}

func (k *Kernel) saveReportScope(s Scope) {
	// Reports start with fresh turn state, but retain the originating task's restrictions.
	mode := s.permissionMode()
	k.mu.Lock()
	saved := s.activity.scope
	saved.Config = s.Config
	saved.permissionCeiling = mode
	saved.AllowedTools, saved.denyAgentSpawn = s.AllowedTools, s.denyAgentSpawn
	saved.minimalPrompt = s.minimalPrompt
	saved.Instructions, saved.profileName, saved.sessionModel = s.Instructions, s.profileName, s.sessionModel
	s.task.reportScope = &saved
	k.mu.Unlock()
}
