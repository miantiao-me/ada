package ada

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miantiao-me/ada/src/plane"
)

var Version = "dev"

var ErrBusy = errors.New("session is running")

type Kernel struct {
	sessionGrants      map[string]map[string]bool
	live               activityTracker
	nextJob            uint64
	rpcMCP             map[string]map[string]rpcServer
	rpcMCPConnections  map[string]string
	Store              *Store
	Config             Config
	CWD                string
	terminalAuthPath   string
	PluginPaths        []string
	DisablePlugins     bool
	llm                *LLM
	pluginHTTP         *pluginHTTPTransport
	ctx                context.Context
	stop               context.CancelFunc
	mu                 sync.Mutex
	modelDefaults      Prompt
	livePermissionMode atomic.Pointer[string]
	catalogNextCheck   time.Time
	files              sync.Mutex
	rules              sync.Mutex
	approvedRules      []string
	hookGrants         map[hookGrant]struct{}
	pluginsMu          sync.Mutex
	pluginSet          atomic.Pointer[pluginSet]
	turns              map[string]context.CancelFunc
	rewinds            map[string]chan struct{}
	startedSessions    map[string]struct{}
	pluginsAnnounced   map[string]struct{}
	activePluginScopes map[string][]runningPluginScope
	activeTurnWork     int
	promptDrivers      []*promptDriver
	promptDriverReady  chan struct{}
	parkedReportStarts []<-chan struct{}
	sessionActivity    map[string]*sessionActivity
	deferredReports    map[string][]queuedAgentReport
	agentJobs          map[string]*agentJob
	agentQueue         []*agentJob
	agentLimit         int
	activeAgents       int
	jobs               map[string]*shellJob
	sinks              map[string]func(Update)
	wg                 sync.WaitGroup
	titleCtx           context.Context
	cancelTitles       context.CancelFunc
	titleJobs          sync.WaitGroup
	pendingTitles      []generatedTitle // guarded by mu
	mcp                *plane.MCP
	mcpConfig          *mcpConfig

	notificationShells    sync.WaitGroup
	notificationSchedule  NotificationSchedule
	drainingNotifications bool          // guarded by mu
	notificationReady     chan struct{} // guarded by mu
	notificationWork      int           // guarded by mu

	orderedTurnEvents    bool
	reportTerminalStalls bool
}

// SetLivePermissionMode publishes the client's permission mode for sessionless plugin calls.
func (k *Kernel) SetLivePermissionMode(mode string) {
	k.livePermissionMode.Store(&mode)
}

func (k *Kernel) currentPermissionMode() string {
	if mode := k.livePermissionMode.Load(); mode != nil {
		return *mode
	}
	return ""
}

type NotificationSchedule uint8

const (
	NotificationsContinuous NotificationSchedule = iota
	NotificationsDuringTurns
)

type OpenOptions struct {
	// ValidateProviders checks file-based settings after opening the store.
	ValidateProviders    bool
	SkipMCPConfig        bool
	NotificationSchedule NotificationSchedule
	// A non-nil ModelContext resolves the startup model before loading MCP.
	ModelContext context.Context
	// LazyModelCatalog lets the models command resolve a listed startup model
	// before reading the disk catalog.
	LazyModelCatalog bool
	// SessionPathBase resolves relative workspace paths recorded by an embedding host.
	SessionPathBase string
	// OrderedTurnEvents publishes turn completions and admits report turns in client event order.
	OrderedTurnEvents bool
	// ReportTerminalStalls reports a stalled prompt while the turn can still deliver updates.
	ReportTerminalStalls bool
	// TerminalAuthPath is the CLI executable that ACP clients use to sign in.
	TerminalAuthPath string
}

func Open(cwd, db string, cfg Config) (*Kernel, error) {
	return OpenWithOptions(cwd, db, cfg, OpenOptions{})
}

func OpenWithOptions(cwd, db string, cfg Config, opts OpenOptions) (*Kernel, error) {
	return openKernel(cwd, db, cfg, nil, opts)
}

func openKernel(cwd, db string, cfg Config, l *LLM, opts OpenOptions) (*Kernel, error) {
	// An embedder can open a workspace before it becomes accessible.
	resolved, pathErr := ResolvePath(cwd, cwd)
	if pathErr == nil {
		cwd = resolved
	} else if opts.SessionPathBase == "" {
		return nil, pathErr
	}
	store, err := OpenStore(db)
	if err != nil {
		return nil, err
	}
	return store.openKernel(cwd, cfg, l, opts)
}

// OpenKernel takes ownership of the store after the CLI resolves the saved workspace.
func (store *Store) OpenKernel(cwd string, cfg Config, opts OpenOptions) (*Kernel, error) {
	return store.openKernel(cwd, cfg, nil, opts)
}

func (store *Store) openKernel(cwd string, cfg Config, l *LLM, opts OpenOptions) (_ *Kernel, err error) {
	defer func() {
		if err != nil {
			store.Close()
		}
	}()
	cfg.liveCatalog = &liveCatalog{
		path:   cfg.env.modelCatalogPath(),
		config: Config{env: cfg.env, Providers: cfg.Providers},
		opened: opts.LazyModelCatalog,
	}
	if opts.ValidateProviders {
		if err := cfg.PrepareCLIProviders(opts.LazyModelCatalog); err != nil {
			return nil, err
		}
	}
	if l == nil {
		l, err = newLLM(cfg)
		if err != nil {
			return nil, err
		}
	}
	if opts.ModelContext != nil && l.mock == nil {
		// A disabled default must not prevent listing models or switching to another one.
		ref := cfg.lookupModel(opts.ModelContext, cfg.Model, opts.LazyModelCatalog)
		if _, err := cfg.selectModel(cfg.Model, ref, false); err != nil {
			return nil, err
		}
	} else if !opts.LazyModelCatalog || cfg.exactModelRef(cfg.Model) == "" {
		_ = cfg.applyCatalog()
	}
	cfg.hostWorkspaceBase = opts.SessionPathBase
	if cfg.hostWorkspaceBase == "" {
		// The CLI may need to re-execute itself after its launch symlink is removed.
		_, _ = defaultSandboxHelper()
	}
	workspace := cfg.startupWorkspace(cwd)
	servers := &mcpConfig{trusted: cfg.trustedProject,
		cwd:              cwd,
		startupDir:       cfg.workspaceDirectory(cwd, workspace),
		startupWorkspace: workspace,
		userFile:         joinPathSpelling(cfg.env.configDir(), "mcp.json"),
	}
	if !opts.SkipMCPConfig {
		if _, err := servers.forProject(cwd); err != nil {
			return nil, err
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	titleCtx, cancelTitles := context.WithCancel(context.Background())
	if l.transport == nil {
		l.transport = cfg.env.newHTTPTransport()
	}
	cfg.secrets = &l.secrets
	store.secrets = cfg.secrets
	cfg.mockFallbackModel = nil
	if l.mock != nil {
		if ref, ok := resolveModel(cfg, cfg.Model); ok && supportedWireAPI(ModelDetails(cfg, ref).API) {
			cfg.Model = ref
		} else {
			// Keep the launch setting visible while scripted requests use their own model.
			cfg.mockFallbackModel = new(cfg.Model)
		}
	}
	k := &Kernel{
		Store: store, Config: cfg, CWD: cwd, llm: l, ctx: ctx, stop: stop,
		terminalAuthPath: opts.TerminalAuthPath,
		pluginHTTP:       newPluginHTTPTransport(l.transport),
		modelDefaults:    Prompt{Model: cfg.Model, Effort: cfg.Effort, Fast: new(cfg.FastMode())},
		titleCtx:         titleCtx, cancelTitles: cancelTitles,
		notificationSchedule: opts.NotificationSchedule,
		orderedTurnEvents:    opts.OrderedTurnEvents,
		reportTerminalStalls: opts.ReportTerminalStalls,
		turns:                map[string]context.CancelFunc{}, startedSessions: map[string]struct{}{}, sessionActivity: map[string]*sessionActivity{},
		rewinds:            map[string]chan struct{}{},
		pluginsAnnounced:   map[string]struct{}{},
		activePluginScopes: map[string][]runningPluginScope{},
		deferredReports:    map[string][]queuedAgentReport{},
		agentJobs:          map[string]*agentJob{}, agentLimit: max(cfg.SubagentParallel, 1),
		jobs: map[string]*shellJob{}, sinks: map[string]func(Update){}, mcp: plane.NewMCPWithTransport(l.transport, Version), mcpConfig: servers,
	}
	l.retryNotice = func(text string) { k.publish(nil, Update{Kind: "notice", Text: text}) }
	return k, nil
}

func (k *Kernel) Close() error {
	k.stop()
	k.mu.Lock()
	for _, c := range k.turns {
		c()
	}
	for _, activity := range k.sessionActivity {
		if activity.report != nil {
			activity.report.cancel()
		}
	}
	for _, agent := range k.agentJobs {
		agent.cancel()
	}
	for _, j := range k.jobs {
		j.cancel()
	}
	k.mu.Unlock()
	k.drainTitles()
	k.closePlugins()
	k.wg.Wait()
	k.mcp.Close()
	k.pluginHTTP.transport.CloseIdleConnections()
	k.llm.transport.CloseIdleConnections()
	k.closeActivity()
	return k.Store.Close()
}

func (k *Kernel) Subscribe(sink func(Update)) func() {
	id := NewID("sink")
	k.mu.Lock()
	k.sinks[id] = sink
	k.mu.Unlock()
	return func() { k.mu.Lock(); delete(k.sinks, id); k.mu.Unlock() }
}

// SubscribeNotices receives notices that do not belong to a session.
func (k *Kernel) SubscribeNotices(sink func(Update)) func() {
	return k.Subscribe(func(u Update) {
		if u.SessionID == "" && u.Kind == "notice" {
			sink(u)
		}
	})
}

func (k *Kernel) publish(local func(Update), u Update) {
	k.mu.Lock()
	if u.ParentSessionID == "" && (u.Kind == "turn_start" || u.Kind == "turn_end" || u.Kind == "error") {
		if activity := k.sessionActivity[u.SessionID]; activity != nil {
			switch u.Kind {
			case "turn_start":
				activity.announced = true
			case "turn_end":
				u.BeforeTurnStart = !activity.announced
				activity.announced = false
			case "error":
				u.BeforeTurnStart = !activity.announced && k.runningTurnLocked(u.SessionID)
			}
		}
	}
	sinks := make([]func(Update), 0, len(k.sinks))
	for _, f := range k.sinks {
		sinks = append(sinks, f)
	}
	k.mu.Unlock()
	if local != nil {
		local(u)
	}
	for _, f := range sinks {
		f(u)
	}
}

func (k *Kernel) Running(id string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	agent := k.agentJobs[id]
	return k.runningTurnLocked(id) || agent != nil && agent.state == agentRunning
}

func (k *Kernel) HasBackgroundWork() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.hasBackgroundWorkLocked()
}

func (k *Kernel) hasBackgroundWorkLocked() bool {
	for _, activity := range k.sessionActivity {
		if activity.pending != 0 || len(activity.reports) != 0 || activity.report != nil {
			return true
		}
	}
	return false
}

func (k *Kernel) runningTurnLocked(id string) bool {
	activity := k.sessionActivity[id]
	return k.turns[id] != nil || activity != nil && activity.report != nil
}

func (k *Kernel) sessionBusyLocked(id string, p Prompt) bool {
	activity := k.sessionActivity[id]
	job := k.agentJobs[id]
	agentBusy := job != nil && (job.state != agentDone || activity != nil) &&
		!(job.state == agentQueued && p.allowQueuedSubagent)
	return k.rewinds[id] != nil || k.turns[id] != nil || agentBusy || activity != nil &&
		(activity.ctx.Err() != nil || activity.report != nil && (!p.AllowDuringReport || !activity.report.ready))
}

func (k *Kernel) Cancel(id string) bool {
	k.mu.Lock()
	cancel := k.sessionCancelLocked(id)
	k.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

func (k *Kernel) sessionCancelLocked(id string) context.CancelFunc {
	cancel := k.turns[id]
	if activity := k.sessionActivity[id]; activity != nil && activity.report != nil {
		cancel = activity.report.cancel
	}
	if agent := k.agentJobs[id]; agent != nil && agent.state == agentRunning {
		cancel = agent.cancel
	}
	return cancel
}

func (k *Kernel) cancelSessionAndChildren(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	// Keep the parent activity alive so the children can deliver their final reports.
	if cancel := k.sessionCancelLocked(id); cancel != nil {
		cancel()
	}
	for _, job := range k.agentJobs {
		if job.parentSession == id && job.state != agentDone {
			job.cancel()
		}
	}
}

func (k *Kernel) cancelSessionTree(id string) <-chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	for sid, activity := range k.sessionActivity {
		if sid != id && activity.scope.Root != id {
			continue
		}
		activity.cancel(nil)
		if cancel := k.turns[sid]; cancel != nil {
			cancel()
		}
		if activity.report != nil {
			activity.report.cancel()
		}
		if job := k.agentJobs[sid]; job != nil {
			job.cancel()
		}
	}
	if activity := k.sessionActivity[id]; activity != nil {
		return activity.idle
	}
	return nil
}

// RequestCancel stops work across the kernel and returns a channel that closes when it settles.
func (k *Kernel) RequestCancel() <-chan struct{} {
	k.mu.Lock()
	var idle []<-chan struct{}
	for sid, activity := range k.sessionActivity {
		idle = append(idle, activity.idle)
		activity.cancel(errKernelInterrupted)
		if cancel := k.turns[sid]; cancel != nil {
			cancel()
		}
		if activity.report != nil {
			activity.report.cancel()
		}
		if agent := k.agentJobs[sid]; agent != nil {
			agent.cancel()
		}
	}
	k.mu.Unlock()
	settled := make(chan struct{})
	go func() {
		for _, done := range idle {
			<-done
		}
		close(settled)
	}()
	return settled
}

func (k *Kernel) NewSession(cwd string) (Session, error) {
	cwd, err := k.sessionDir(cwd)
	if err != nil {
		return Session{}, err
	}
	return k.Store.NewSession(cwd)
}

func (k *Kernel) sessionWorkspace(cwd string) string {
	return k.sessionWorkspaceAt(cwd, k.Config.hostWorkspaceBase)
}

func (k *Kernel) sessionWorkspaceAt(cwd, hostBase string) string {
	if hostBase != "" {
		// Embedded sessions keep the host's literal path in the store.
		cwd = HostWorkspacePath(hostBase, cwd)
	}
	workspace, err := ResolvePath(k.CWD, cwd)
	if err != nil {
		// An unavailable workspace can still hold a conversation and its history.
		return AbsoluteFilePath(k.CWD, cwd)
	}
	return workspace
}

func (k *Kernel) sessionDir(cwd string) (string, error) {
	if cwd == "" {
		cwd = k.CWD
	}
	cwd, err := ResolvePath(k.CWD, cwd)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("working directory is not a directory")
	}
	return cwd, nil
}

func (k *Kernel) activeRules(s Scope) Rules {
	k.rules.Lock()
	defer k.rules.Unlock()
	rules := s.Config.Permissions
	if len(k.approvedRules) > 0 {
		rules.Allow = slices.Concat(rules.Allow, k.approvedRules)
	}
	return rules
}

func (k *Kernel) allowAlways(s Scope, rules []string) {
	if len(rules) == 0 {
		return
	}
	k.rules.Lock()
	for _, rule := range rules {
		anchored := anchorPermissionRule(s.Session.CWD, rule)
		if !slices.Contains(k.approvedRules, anchored) {
			k.approvedRules = append(k.approvedRules, anchored)
		}
	}
	k.rules.Unlock()
	k.saveRules(s, rules)
}

func (k *Kernel) saveRules(s Scope, rules []string) {
	path := joinPathSpelling(k.Config.env.configDir(), "projects.json")
	workspace := s.Session.CWD
	if s.Config.hostWorkspaceBase != "" {
		workspace = s.workspacePath()
	}
	if err := addPermissionRules(path, workspace, rules); err != nil {
		k.publish(nil, Update{Kind: "notice", Text: s.redact("could not save the rule to projects.json: " + err.Error())})
		return
	}
	k.publish(nil, Update{Kind: "notice", Text: s.redact(fmt.Sprintf("always allowing %s (saved to %s)", strings.Join(rules, ", "), path))})
}
