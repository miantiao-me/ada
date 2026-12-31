package ada

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestRecoveryDecisions(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, limit := range []int{maxModelAttempts, maxContextOverflows, maxOutputCutoffs, maxEmptyRetries} {
		if !canRetry(t.Context(), limit-1, limit) || canRetry(t.Context(), limit, limit) || canRetry(ctx, 0, limit) {
			t.Errorf("unexpected retry at limit %d", limit)
		}
	}
	if retryBackoff(1, 2*time.Second, 20) != 2400*time.Millisecond || retryBackoff(2, 0, 20) != 1600*time.Millisecond {
		t.Fatal("incorrect retry jitter")
	}
}

func TestTurnStopsRetryingEmptyAndTruncatedReplies(t *testing.T) {
	for _, tc := range []struct {
		reply, stop string
		steps       int
	}{
		{`{}`, "end_turn", 2},
		{`{"text":"part","stop_reason":"max_tokens"}`, "max_tokens", 3},
	} {
		k, dir := mockKernel(t, strings.Repeat(tc.reply+"\n", tc.steps)+`{"text":"unexpected"}`, func(c *Config) { c.Titles = false })
		s, err := k.NewSession(dir)
		if err != nil {
			t.Fatal(err)
		}
		result, err := k.Prompt(t.Context(), s.ID, Prompt{Text: "go"})
		if err != nil || result.Stop != tc.stop || result.Steps != tc.steps {
			t.Errorf("reply %s stopped at %q after %d steps, err = %v", tc.reply, result.Stop, result.Steps, err)
		}
	}
}

func TestReportWriteFailureRetainsOnlyUndeliveredReports(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"Received."}`, func(c *Config) { c.Titles = false })
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := k.Store.Append(ctx, s.ID, "user", wire.Object{"text": "Start"}, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	var batch []queuedAgentReport
	var waiters []<-chan struct{}
	for _, id := range []string{"first", "second", "third"} {
		report := queuedAgentReport{payload: wire.Object{"agent_id": id}, settled: make(chan struct{})}
		// A ticket would mask a duplicate delivery of the first report.
		if id != "first" {
			report.ticket, err = k.queueReport(s.ID, id, "general", id)
			if err != nil {
				t.Fatal(err)
			}
		}
		batch = append(batch, report)
		waiters = append(waiters, report.settled)
	}
	if _, err := k.Store.db.Exec(`CREATE TRIGGER reject_second BEFORE INSERT ON events
		WHEN NEW.kind='agent_report' AND instr(CAST(NEW.payload AS TEXT), 'second') > 0
		BEGIN SELECT RAISE(ABORT, 'report write failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := k.appendAgentReports(ctx, s.ID, batch); err == nil || !strings.Contains(err.Error(), "report write failed") {
		t.Fatalf("batch write = %v", err)
	}
	for i, done := range waiters {
		select {
		case <-done:
		default:
			t.Fatalf("report %d still waiting after failed delivery", i)
		}
	}
	if _, err := k.Store.db.Exec("DROP TRIGGER reject_second"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Prompt(ctx, s.ID, Prompt{Text: "Continue"}); err != nil {
		t.Fatal(err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, event := range events {
		if event.Kind == "agent_report" {
			got = append(got, wire.Str(wire.Parse(string(event.Payload))["agent_id"]))
		}
	}
	if strings.Join(got, ",") != "first,second,third" {
		t.Fatalf("reports after resuming = %v", got)
	}
}

func TestBackgroundReportWriteFailureWaitsForNextPrompt(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"task":"count","background":true}}
{"text":"parent"}
{"agent":"general","text":"child answer"}
{"text":"received"}`, func(c *Config) { c.Titles = false })
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.db.Exec(`CREATE TRIGGER reject_reports BEFORE INSERT ON events
		WHEN NEW.kind='agent_report' BEGIN SELECT RAISE(ABORT, 'cannot save report'); END`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := k.Prompt(ctx, s.ID, Prompt{Text: "Start", Mode: "yolo"}); err == nil || !strings.Contains(err.Error(), "cannot save report") {
		t.Fatalf("background report failure = %v", err)
	}
	if ctx.Err() != nil || k.HasBackgroundWork() {
		t.Fatal("failed delivery kept the session busy")
	}
	if _, err := k.Store.db.Exec("DROP TRIGGER reject_reports"); err != nil {
		t.Fatal(err)
	}
	if result, err := k.Prompt(ctx, s.ID, Prompt{Text: "Continue"}); err != nil || result.Text != "received" {
		t.Fatalf("next prompt = %q, %v", result.Text, err)
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	var answers []string
	for _, event := range events {
		if event.Kind == "agent_report" {
			answers = append(answers, wire.Str(wire.ParseExact(event.Payload)["report"]))
		}
	}
	if len(answers) != 1 || answers[0] != "child answer" {
		t.Fatalf("recovered answers = %q", answers)
	}
}

func TestLiveAndRecoveredReports(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"ok"}`)
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first, err := k.Store.Append(ctx, s.ID, "user", wire.Object{"text": "first"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := k.Store.Append(ctx, s.ID, "user", wire.Object{"text": "second"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	k.track(s.ID, "", "running", anchor.ID)
	k.waitingForPermission(s.ID, 1)
	rows, err := k.LiveSessions()
	if err != nil || len(rows) != 1 || rows[0].State != "waiting" || k.Interrupted(s.ID) {
		t.Fatal(rows, err)
	}
	for _, child := range []string{"done", "abandoned"} {
		id, err := k.queueReport(s.ID, child, "general", child)
		if err != nil {
			t.Fatal(err)
		}
		if child == "done" {
			if err := k.Store.finishReport(id, wire.Object{"agent_id": child, "report": "complete"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := k.recoverReports(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if err := k.live.lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if rows, err = k.LiveSessions(); err != nil || len(rows) != 0 || !k.Interrupted(s.ID) {
		t.Fatal(rows, err)
	}
	if err := k.Store.MoveHead(s.ID, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := k.recoverReports(ctx, s.ID); err != nil {
		t.Fatal(err)
	}
	if events, err := k.Store.Events(s.ID, true); err != nil || len(events) != 1 || k.Interrupted(s.ID) {
		t.Fatal(events, err)
	}
	if err := k.Store.MoveHead(s.ID, anchor.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := k.recoverReports(ctx, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	events, err := k.Store.Events(s.ID, true)
	if err != nil || len(events) != 4 || events[2].Kind != "agent_report" || !strings.Contains(string(events[2].Payload), "complete") || !strings.Contains(string(events[3].Payload), "interrupted") {
		t.Fatal(events, err)
	}
}

func TestBackgroundReportSavedBeforeAgentEnd(t *testing.T) {
	k, dir := mockKernel(t, `{"tool":"agent","input":{"description":"test","task":"count","background":true}}
{"text":"parent","delay_ms":100}
{"agent":"general","text":"child answer"}
{"text":"done"}`, func(c *Config) { c.Titles = false })
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	var saved string
	_, err = k.Prompt(t.Context(), s.ID, Prompt{Text: "start", Mode: "yolo", Emit: func(u Update) {
		if u.Kind == "agent_end" {
			if err := k.Store.db.QueryRow("SELECT payload FROM ada_reports WHERE parent=?", s.ID).Scan(&saved); err != nil {
				t.Error(err)
			}
		}
	}})
	if err != nil || !strings.Contains(saved, "child answer") {
		t.Fatalf("agent_end payload %q: %v", saved, err)
	}
}

func TestActivityDatabaseAliasAndAbandonedRuns(t *testing.T) {
	k, dir := mockKernel(t, `{"text":"ok"}`)
	alias := filepath.Join(dir, "alias.db")
	if err := os.Symlink(filepath.Join(dir, "session.db"), alias); err != nil {
		t.Skip(err)
	}
	s, err := k.NewSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	e, err := k.Store.Append(t.Context(), s.ID, "user", wire.Object{"text": "first"}, 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	k.track(s.ID, "", "running", e.ID)
	if _, err := k.queueReport(s.ID, "child", "general", "test"); err != nil {
		t.Fatal(err)
	}
	other, err := Open(dir, alias, k.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if rows, err := other.LiveSessions(); err != nil || len(rows) != 1 || other.Interrupted(s.ID) {
		t.Fatal(rows, err)
	}
	if err := other.recoverReports(t.Context(), s.ID); err != nil {
		t.Fatal(err)
	}
	if events, err := other.Store.Events(s.ID, true); err != nil || len(events) != 1 {
		t.Fatal(events, err)
	}
	k.track("child", s.ID, "running", e.ID)
	k.track("idle", "", "idle", "")
	if err := k.live.lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if rows, err := other.LiveSessions(); err != nil || len(rows) != 0 || !other.Interrupted(s.ID) {
		t.Fatal(rows, err)
	}
	if _, err := os.Stat(k.live.lock.Path()); !os.IsNotExist(err) {
		t.Fatal("abandoned lock", err)
	}
	var remaining int
	if err := other.Store.db.QueryRow("SELECT count(*) FROM ada_activity WHERE owner=?", k.live.owner).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatal(remaining, err)
	}
}
