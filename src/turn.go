package ada

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/miantiao-me/ada/src/wire"
)

type Update struct {
	Kind             string  `json:"kind"`
	SessionID        string  `json:"session_id"`
	Text             string  `json:"text"`
	ToolID           string  `json:"tool_id"`
	ToolName         string  `json:"tool_name"`
	IsError          bool    `json:"is_error"`
	ParentSessionID  string  `json:"parent_session_id"`
	ParentToolID     string  `json:"parent_tool_id"`
	RootSessionID    string  `json:"root_session_id"`
	Agent            string  `json:"agent"`
	Depth            int     `json:"depth"`
	TokensIn         int     `json:"tokens_in"`
	TokensOut        int     `json:"tokens_out"`
	Cost             float64 `json:"cost_usd"`
	Raw              string  `json:"raw"`
	MessageID        string  `json:"message_id"`
	BackgroundReport bool    `json:"-"`
	BeforeTurnStart  bool    `json:"-"`
	innerTool        bool
	toolMessageID    string
	turnError        string
}

type Usage struct {
	Input     int `json:"input_tokens"`
	Output    int `json:"output_tokens"`
	CacheRead int `json:"cache_read_input_tokens"`
}

func (u *Usage) add(other Usage) {
	u.Input += other.Input
	u.Output += other.Output
	u.CacheRead += other.CacheRead
}

type Result struct {
	Type             string  `json:"type"`
	Session          string  `json:"session_id"`
	Model            string  `json:"model"`
	Stop             string  `json:"stop_reason"`
	IsError          bool    `json:"is_error"`
	Error            string  `json:"error"`
	Text             string  `json:"result"`
	Steps            int     `json:"steps"`
	Usage            Usage   `json:"usage"`
	Cost             float64 `json:"cost_usd"`
	BackgroundReport bool    `json:"-"`
}

type Prompt struct {
	sessionBase *Config
	Question    QuestionHandler `json:"-"`
	Task        TaskOptions     `json:"task,omitzero"`
	Recover     bool            `json:"recover,omitempty"`
	OnTask      func(string)    `json:"-"`
	OnSteer     func(string)    `json:"-"` // Redacted guidance after the prompt hooks accept it.
	host        *hostTools
	claim       *recoveryClaim
	run         *taskRun
	Text        string       `json:"text"`
	Model       string       `json:"model"`
	Effort      string       `json:"effort"`
	Fast        *bool        `json:"fast"`
	Blocks      []wire.Block `json:"-"`
	Approve     Approve      `json:"-"`
	// Emit may receive title and notification hook updates after the turn result.
	Emit func(Update) `json:"-"`
	Done func(Result) `json:"-"`
	Mode string       `json:"-"`
	// ActivePermissionMode may be called concurrently. An empty result uses the turn's mode.
	ActivePermissionMode func() string `json:"-"`
	// AllowDuringReport lets an interactive prompt start while an automatic report is in flight.
	AllowDuringReport bool `json:"-"`
	// DirectReportsOnly returns from Prompt once this session's own background reports settle.
	DirectReportsOnly   bool `json:"-"`
	promptDriver        *promptDriver
	allowQueuedSubagent bool
	interruptOnCancel   bool
	lockReplyCommit     func(string) func()
	requestKey          string
	acceptCommand       func(context.Context) error
	command             string
	mcpContext          wire.Object
}

type turnContext struct {
	Text   string `json:"text"`
	Source string `json:"source"`
}

// Fields are guarded by Kernel.mu. Child work can outlive its turn.
type sessionActivity struct {
	unlock            func()
	task              *taskRun
	ctx               context.Context
	cancel            context.CancelCauseFunc
	idle              chan struct{}
	directIdle        chan struct{}
	turnDone          chan struct{}
	terminalTurn      *turnWork
	pending           int
	parent            *sessionActivity
	children          int
	finishing         int
	reports           []queuedAgentReport
	scope             Scope
	resume            Prompt
	report            *reportTurnState
	reportPreparing   <-chan struct{}
	modelHooks        *toolEvents
	modelResponseTail <-chan struct{}
	updates           turnUpdatePhase
	announced         bool
}

type promptDriver struct {
	approve      Approve
	session      string // resolved when the turn is admitted, guarded by Kernel.mu
	done         chan struct{}
	ending       bool // guarded by Kernel.mu
	readyReports []<-chan struct{}
	priorReports []<-chan struct{}
}

type turnUpdatePhase uint8

const (
	turnPreparing turnUpdatePhase = iota
	turnTimersReady
	turnUpdatesReady
)

type sessionTurnLocks struct {
	mu   sync.Mutex
	byID map[string]*turnLock
}

type turnLock struct {
	sync.Mutex
	refs int
}

// Orders changes and snapshots of a session without blocking other sessions.
func (l *sessionTurnLocks) lock(id string) func() {
	l.mu.Lock()
	lock := l.byID[id]
	if lock == nil {
		if l.byID == nil {
			l.byID = make(map[string]*turnLock)
		}
		lock = &turnLock{}
		l.byID[id] = lock
	}
	lock.refs++
	l.mu.Unlock()

	lock.Lock()
	return func() {
		lock.Unlock()
		l.mu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(l.byID, id)
		}
		l.mu.Unlock()
	}
}

type reportTurnState struct {
	cancel context.CancelFunc
	done   <-chan struct{}
	ready  bool
}

type reportAdmission struct {
	reportYielded        chan struct{}
	childYielded         chan struct{}
	childMayComplete     <-chan struct{}
	allowChildCompletion func()
}

func newReportAdmission(queued bool) *reportAdmission {
	childMayComplete := make(chan struct{})
	admission := &reportAdmission{childMayComplete: childMayComplete, allowChildCompletion: sync.OnceFunc(func() { close(childMayComplete) })}
	if queued {
		admission.reportYielded = make(chan struct{})
		admission.childYielded = make(chan struct{})
	}
	return admission
}

type reportDelivery struct {
	initial      []queuedAgentReport
	firstStep    []queuedAgentReport
	started      chan struct{}
	admit        *reportAdmission
	pausedBy     *promptDriver
	firstRequest chan struct{}
}

func (k *Kernel) Start(ctx context.Context, id string, p Prompt) (<-chan Result, error) {
	return k.start(ctx, k.Store, id, p, false)
}

// SetReportModel updates the model settings used by background requests.
func (k *Kernel) SetReportModel(model, effort string, fast bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.modelDefaults = Prompt{Model: model, Effort: effort, Fast: new(fast)}
}

func (k *Kernel) defaultFastMode() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if fast := k.modelDefaults.Fast; fast != nil {
		return *fast
	}
	return k.Config.FastMode()
}

func (k *Kernel) start(ctx context.Context, store *Store, id string, p Prompt, reportTurn bool) (<-chan Result, error) {
	session, err := store.Session(id)
	if err != nil {
		return nil, err
	}
	hostBase := k.Config.hostWorkspaceBase
	if hostBase != "" {
		// A host can change directories between calls. Keep one base for the turn's tools and policy.
		base, err := syscall.Getwd()
		if err == nil {
			hostBase = base
		} else if !filepath.IsAbs(cmp.Or(session.CWD, k.Config.startupWorkspace(k.CWD))) {
			return nil, err
		}
	}
	session, cfg := k.sessionForTurn(session, hostBase)
	if base := p.sessionBase; base != nil {
		cfg.Task, cfg.resumePolicy = base.Task, base.resumePolicy
		cfg.Permissions = base.Permissions
		cfg.PermissionMode = base.PermissionMode
		cfg.Sandbox, cfg.Network = base.Sandbox, base.Network
	}
	return k.startConfigured(ctx, store, session, cfg, p, reportTurn)
}

func (k *Kernel) sessionForTurn(session Session, hostBase string) (Session, Config) {
	workspace := cmp.Or(session.CWD, k.Config.startupWorkspace(k.CWD))
	cwd := k.sessionWorkspaceAt(workspace, hostBase)
	// The prompt shows the saved workspace spelling, while file access uses the resolved directory.
	if workspace != cwd && (filepath.IsAbs(workspace) || hostBase != "") {
		session.originalCWD = new(workspace)
	}
	session.CWD = cwd
	cfg := k.sessionConfig(cwd)
	cfg.hostWorkspaceBase = hostBase
	return session, cfg
}

func (k *Kernel) startConfigured(ctx context.Context, store *Store, session Session, cfg Config, p Prompt, reportTurn bool) (<-chan Result, error) {
	id := session.ID
	if cfg.PermissionMode == "read-only" {
		p.Mode = "read-only"
		p.ActivePermissionMode = nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ctx.Err() != nil {
		return nil, k.ctx.Err()
	}
	if reportTurn {
		p.AllowDuringReport, p.allowQueuedSubagent = false, false
	}
	if k.sessionBusyLocked(id, p) {
		return nil, ErrBusy
	}
	activity, err := k.activityLocked(store, &session)
	if err != nil {
		return nil, err
	}
	if p.promptDriver != nil {
		p.promptDriver.session = id
	}
	turnEvents := activity.scope.turnEvents
	if k.orderedTurnEvents && turnEvents == nil {
		turnEvents = &toolEvents{wake: make(chan struct{}, 1)}
		go turnEvents.run(activity.idle)
	}
	var emitMu sync.Mutex
	emit := func(u Update) {
		if u.SessionID == id {
			emitMu.Lock()
			defer emitMu.Unlock()
		}
		k.publish(p.Emit, u)
	}
	// A direct prompt uses a root scope even when the saved session was a subagent.
	session.ParentSession, session.Agent = "", ""
	activity.scope = Scope{Session: session, Config: cfg, Approve: p.Approve, Question: p.Question, Root: id, activity: activity, replay: k.llm.replay != nil, Emit: emit, livePermissionMode: p.ActivePermissionMode, turnEvents: turnEvents, promptDriver: p.promptDriver}
	activity.scope.lockReplyCommit = p.lockReplyCommit
	activity.scope.host = p.host
	if !reportTurn {
		activity.task = p.run
		if activity.task == nil {
			activity.task = p.newTaskRun()
		}
		activity.scope.task = activity.task
	}
	activity.resume = Prompt{Mode: p.Mode, Done: p.Done}
	return k.startSessionLocked(ctx, activity, p, reportTurn, nil), nil
}

func (k *Kernel) sessionConfig(cwd string) Config {
	cfg := k.Config
	if cwd != k.CWD {
		cfg.setWorkspaceWriteRoot(cwd)
	}
	return cfg
}

func (k *Kernel) activityLocked(store *Store, session *Session) (*sessionActivity, error) {
	id := session.ID
	unlock, err := k.Store.lockSession(id)
	if err != nil {
		return nil, err
	}
	// The head may have moved since resolving the session ID. Keep using
	// the caller's reader so ACP admission does not wait on a pending write.
	if err := store.db.QueryRow("SELECT COALESCE(head,'') FROM sessions WHERE id=?", id).Scan(&session.Head); err != nil {
		unlock()
		return nil, err
	}
	if activity := k.sessionActivity[id]; activity != nil {
		unlock()
		return activity, nil
	}
	activity := &sessionActivity{idle: make(chan struct{}), unlock: unlock}
	activity.ctx, activity.cancel = context.WithCancelCause(k.ctx)
	k.sessionActivity[id] = activity
	return activity, nil
}

var (
	errTurnFinished      = errors.New("turn finished")
	errKernelInterrupted = errors.New("kernel interrupted")
)

func (k *Kernel) startSessionLocked(ctx context.Context, activity *sessionActivity, p Prompt, reportTurn bool, admission *reportAdmission) <-chan Result {
	s := activity.scope
	id := s.Session.ID
	if reports := k.deferredReports[id]; len(reports) != 0 {
		for i := range reports {
			reports[i].origin = nil
		}
		activity.reports = append(reports, activity.reports...)
		delete(k.deferredReports, id)
	}
	var reports *reportDelivery
	if reportTurn && !s.replay {
		if admission == nil {
			admission = newReportAdmission(false)
		}
		if len(activity.reports) > 0 {
			if origin := activity.reports[0].origin; origin != nil && origin.reportScope != nil {
				s = *origin.reportScope
				p.Mode = stricterPermissionMode(p.Mode, s.permissionCeiling)
				if s.profileName != "" {
					p.Model, p.Effort = s.Config.Model, s.Config.Effort
				}
			}
		}
		reports = &reportDelivery{initial: activity.takeReports(s.task), admit: admission}
		if driver := s.promptDriver; driver != nil && driver.ending && driver.session != id {
			reports.pausedBy = driver
			reports.firstRequest = make(chan struct{})
			k.parkedReportStarts = append(k.parkedReportStarts, reports.firstRequest)
		}
	}
	s.state = &scopeState{tools: map[string]wire.Tool{}}
	s.reportTurn = reportTurn
	if reportTurn && s.Depth > 0 {
		// The report wakes the saved session with a new root turn. Keep its delegated tool policy.
		s.turnRoot = &scopeTurnRoot{id: id, depth: s.Depth}
		s.Session.ParentSession, s.Session.Agent = "", ""
		s.Instructions = ""
		s.Config.MaxSteps = k.Config.MaxSteps
	}
	caller := ctx
	ctx, cancel := context.WithCancelCause(ctx)
	stop := func() { cancel(context.Canceled) }
	done := make(chan struct{})
	activity.turnDone = done
	if reportTurn {
		activity.report = &reportTurnState{cancel: stop, done: done}
	} else {
		activity.updates = turnPreparing
		k.turns[id] = stop
	}
	k.wakeNotificationHooksLocked()
	k.wg.Add(1)
	out := make(chan Result, 1)
	var delivered sync.Once
	if k.notificationSchedule == NotificationsContinuous || !reportTurn && k.reportTerminalStalls {
		s.turnWork = k.beginTurnWorkLocked()
	}
	if !reportTurn && k.reportTerminalStalls {
		model := cmp.Or(p.Model, s.Config.Model)
		t := s.turnWork
		t.ctx = ctx
		// The caller can still receive updates while the turn drains.
		t.stalled = func() {
			delivered.Do(func() {
				r := Result{Type: "result", Session: id, Model: model, Stop: "error", IsError: true, Error: "the turn stalled (an awaited operation can never settle)"}
				if p.Done != nil {
					p.Done(r)
				}
				out <- r
			})
		}
		activity.terminalTurn = t
	}
	var begin chan struct{}
	events := s.turnEvents
	if reports != nil && reports.pausedBy == nil && events != nil {
		begin = make(chan struct{})
		reports.started = make(chan struct{})
		events.enqueue(func() {
			// Admit the first step after the completions already waiting in the queue.
			k.mu.Lock()
			reports.firstStep = activity.takeReports(s.task)
			k.mu.Unlock()
			close(begin)
			<-reports.started
		})
	}
	go func() {
		defer k.wg.Done()
		if begin != nil {
			<-begin
		}
		if !reportTurn {
			s.task.transition("running")
		}
		r := k.runTurn(ctx, &s, p, reports, nil)
		if s.Depth == 0 && s.task != nil {
			s.task.mu.Lock()
			s.task.last = r
			s.task.mu.Unlock()
			k.mu.Lock()
			more := s.task.background != 0 || slices.ContainsFunc(activity.reports, func(report queuedAgentReport) bool {
				return report.origin == nil || report.origin == s.task
			})
			k.mu.Unlock()
			if !more || r.Stop != "end_turn" || r.IsError {
				s.task.finish(r)
				for _, m := range s.task.take(true) {
					_, _ = k.Store.Append(context.WithoutCancel(ctx), id, "steer_undelivered", wire.Object{"message_id": m.ID}, 0, 0, false)
				}
			}
		}
		k.finishActivity(id)
		cancel(errTurnFinished)
		s.completeTurn(&r, func() {
			k.mu.Lock()
			s.turnWork.addLocked(-1)
			if reportTurn {
				activity.report = nil
			} else {
				delete(k.turns, id)
				activity.terminalTurn = nil
			}
			if p.interruptOnCancel && caller.Err() != nil {
				activity.cancel(errKernelInterrupted)
			}
			// An interrupted turn leaves its pending reports for the next prompt.
			if len(activity.reports) != 0 && context.Cause(activity.ctx) == errKernelInterrupted && k.ctx.Err() == nil {
				k.deferredReports[id] = append(k.deferredReports[id], activity.reports...)
				activity.reports = nil
			}
			if d := s.promptDriver; d != nil && d.session == id && activity.pending == 0 && len(activity.reports) == 0 {
				d.ending = true
			}
			activity.finishing++
			k.mu.Unlock()
			k.flushTitles(activity)
			if reports == nil || reports.pausedBy == nil {
				s.Update(Update{Kind: "turn_end", Text: r.Stop, TokensIn: r.Usage.Input, TokensOut: r.Usage.Output, IsError: r.IsError, Cost: r.Cost, turnError: r.Error})
			}
			if p.Done == nil {
				s.releaseReplyCommit()
			}
		})
		if admission != nil {
			admission.allowChildCompletion()
		}
		// The notification reports the outcome after the turn's context ends.
		if reports == nil || reports.pausedBy == nil {
			k.notify(k.ctx, s, "turn_end", r.Stop)
		}
		var sendResult bool
		delivered.Do(func() {
			sendResult = true
			if p.Done != nil {
				p.Done(r)
			}
		})
		// ACP v1 sends the prompt result from Done before accepting a close.
		s.releaseReplyCommit()
		k.mu.Lock()
		if p.interruptOnCancel && caller.Err() != nil {
			activity.cancel(errKernelInterrupted)
		}
		activity.finishing--
		k.advanceSessionLocked(id, nil)
		close(done)
		k.mu.Unlock()
		if sendResult {
			out <- r
		}
		close(out)
	}()
	return out
}

func (k *Kernel) emitTurnStart(s Scope, eventID, text string) {
	if s.Depth != 0 && !s.reportTurn {
		return
	}
	if k.notificationSchedule == NotificationsDuringTurns {
		// A blocking client announces the new title before pumping pending work.
		k.mu.Lock()
		s.activity.updates = max(s.activity.updates, turnTimersReady)
		k.mu.Unlock()
		k.runPendingPluginTimers(k.ctx)
		k.flushTitles(s.activity)
	}
	k.track(s.Session.ID, "", "running", eventID)
	s.Update(Update{Kind: "turn_start", Text: eventID, Raw: text})
}

func (k *Kernel) promptWait(id string, afterPrompt bool) <-chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	if done := k.rewinds[id]; done != nil {
		return done
	}
	if activity := k.sessionActivity[id]; activity != nil {
		if activity.ctx.Err() != nil {
			return activity.idle
		}
		if activity.report != nil {
			return activity.report.done
		}
		if k.turns[id] != nil || !afterPrompt && activity.finishing != 0 {
			return activity.turnDone
		}
	}
	return nil
}

func (k *Kernel) advanceSessionLocked(id string, admission *reportAdmission) bool {
	activity := k.sessionActivity[id]
	if activity == nil || k.rewinds[id] != nil || k.turns[id] != nil || activity.report != nil || activity.finishing != 0 {
		return false
	}
	replay := k.llm.replay
	if k.ctx.Err() == nil && (len(activity.reports) != 0 || (replay != nil && replay.deep && len(replay.dueReports(id, false)) != 0)) {
		p := k.modelDefaults
		p.Mode, p.Done = activity.resume.Mode, activity.resume.Done
		k.startSessionLocked(activity.ctx, activity, p, true, admission)
		return true
	}
	if activity.pending != 0 {
		return false
	}
	if activity.directIdle != nil {
		close(activity.directIdle)
		activity.directIdle = nil
	}
	if activity.children == 0 {
		k.forgetReportsLocked(activity.reports)
		activity.cancel(nil)
		delete(k.sessionActivity, id)
		activity.unlock()
		close(activity.idle)
		if parent := activity.parent; parent != nil {
			parent.children--
			k.advanceSessionLocked(parent.scope.Session.ID, nil)
		}
	}
	return false
}

func (k *Kernel) waitIdle(ctx context.Context, id string) {
	k.mu.Lock()
	a := k.sessionActivity[id]
	k.mu.Unlock()
	if a != nil {
		select {
		case <-a.idle:
		case <-ctx.Done():
		}
	}
}

func (k *Kernel) waitDirectIdle(ctx context.Context, id string) {
	k.mu.Lock()
	var idle <-chan struct{}
	if activity := k.sessionActivity[id]; activity != nil &&
		(activity.pending != 0 || activity.report != nil || activity.finishing != 0 || k.turns[id] != nil) {
		if activity.directIdle == nil {
			activity.directIdle = make(chan struct{})
		}
		idle = activity.directIdle
	}
	k.mu.Unlock()
	if idle != nil {
		select {
		case <-idle:
		case <-ctx.Done():
		}
	}
}

func (k *Kernel) beginPromptDriver(driver *promptDriver) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.promptDrivers = append(k.promptDrivers, driver)
	driver.priorReports = slices.Clone(k.parkedReportStarts)
	if k.promptDriverReady != nil {
		close(k.promptDriverReady)
		k.promptDriverReady = nil
	}
}

// Blocking clients pump work during a prompt. A detached reply can arrive while the client is idle.
func (k *Kernel) activePromptDriver(ctx context.Context, preferred *promptDriver) *promptDriver {
	for {
		k.mu.Lock()
		if len(k.promptDrivers) != 0 {
			driver := k.promptDrivers[len(k.promptDrivers)-1]
			if slices.Contains(k.promptDrivers, preferred) {
				driver = preferred
			}
			k.mu.Unlock()
			return driver
		}
		if k.promptDriverReady == nil {
			k.promptDriverReady = make(chan struct{})
		}
		ready := k.promptDriverReady
		k.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return nil
		case <-k.ctx.Done():
			return nil
		}
	}
}

func (k *Kernel) canAdvancePrompt(ctx context.Context, s Scope) bool {
	return s.promptDriver == nil || k.activePromptDriver(ctx, s.promptDriver) != nil
}

func (k *Kernel) Prompt(ctx context.Context, id string, p Prompt) (Result, error) {
	p.interruptOnCancel = true
	if p.DirectReportsOnly {
		p.promptDriver = &promptDriver{approve: p.Approve, done: make(chan struct{})}
		k.beginPromptDriver(p.promptDriver)
		defer func() {
			// The client is still receiving events while interrupted work saves its reports.
			if ctx.Err() != nil {
				<-k.RequestCancel()
			}
			k.mu.Lock()
			k.promptDrivers = slices.DeleteFunc(k.promptDrivers, func(driver *promptDriver) bool { return driver == p.promptDriver })
			close(p.promptDriver.done)
			k.mu.Unlock()
		}()
	}
	p.run = p.newTaskRun()
	results, err := k.Start(ctx, id, p)
	if err != nil {
		return Result{}, err
	}
	result := <-results
	if p.DirectReportsOnly {
		k.waitDirectIdle(ctx, result.Session)
		k.mu.Lock()
		ready := slices.Clone(p.promptDriver.readyReports)
		k.mu.Unlock()
		for _, settled := range ready {
			select {
			case <-settled:
			case <-ctx.Done():
			case <-k.ctx.Done():
			}
		}
	} else {
		k.waitIdle(ctx, result.Session)
	}
	// Only this request's final reply can replace the initial turn or a terminal stall.
	p.run.mu.Lock()
	last := p.run.last
	p.run.mu.Unlock()
	if last.Type != "" {
		result.Text = last.Text
		if last.BackgroundReport && !result.IsError && result.Stop == "end_turn" {
			result.Stop, result.Error, result.IsError = last.Stop, last.Error, last.IsError
		}
	}
	if result.IsError {
		return result, errors.New(result.Error)
	}
	return result, nil
}

func (k *Kernel) LastModel(id string) string {
	return k.Store.lastModel(id)
}

func (s *Store) lastModel(id string) string {
	event, err := s.latestEventOnHeadPath(id, "assistant")
	if err != nil {
		return ""
	}
	var payload wire.Object
	if !decodeStoredEvent(event.Payload, &payload) {
		return ""
	}
	if ref := wire.Str(payload["session_model"]); ref != "" {
		return ref
	}
	src := wire.Str(payload["src"])
	_, ref, _ := strings.Cut(src, "|")
	return ref
}

// ResumeModel applies the session's last model to cfg and returns its ref if unavailable.
func (k *Kernel) ResumeModel(ctx context.Context, id string, cfg *Config) string {
	if k.llm.mock != nil {
		return ""
	}
	ref := k.LastModel(id)
	if ref == "" || ref == cfg.Model {
		return ""
	}
	if _, err := cfg.SetModel(ctx, ref); err != nil {
		return ref
	}
	return ""
}
