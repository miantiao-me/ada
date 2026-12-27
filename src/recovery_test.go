package ada

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miantiao-me/ada/src/wire"
)

func TestRecoveryDecisions(t *testing.T) {
	for _, tc := range []struct {
		event recoveryEvent
		state recoveryState
		want  recoveryAction
	}{
		{requestFailed, recoveryState{attempts: 1}, retryRequest},
		{requestFailed, recoveryState{attempts: maxModelAttempts}, stopRecovery},
		{requestFailed, recoveryState{after: 6 * time.Minute}, retryTooLate},
		{contextExceeded, recoveryState{cancelled: true}, stopRecovery},
		{contextExceeded, recoveryState{attempts: 1}, compactRequest},
		{contextExceeded, recoveryState{attempts: 2}, stopRecovery},
		{outputClipped, recoveryState{attempts: maxOutputCutoffs}, stopRecovery},
		{emptyReply, recoveryState{attempts: 1}, stopRecovery},
	} {
		if got := tc.state.next(tc.event); got != tc.want {
			t.Errorf("%+v: got %d want %d", tc.state, got, tc.want)
		}
	}
	if (recoveryState{attempts: 1, after: 2 * time.Second}).backoff(20) != 2400*time.Millisecond ||
		(recoveryState{attempts: 2}).backoff(20) != 1600*time.Millisecond {
		t.Fatal("incorrect retry jitter")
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
