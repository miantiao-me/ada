package ada

import (
	"sync"
	"sync/atomic"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type Scope struct {
	routeReason         string
	Question            QuestionHandler
	profileName         string
	minimalPrompt       bool
	sessionModel        string
	task                *taskRun
	host                *hostTools
	replay              bool
	reportTurn          bool
	AllowedTools        []string
	toolLimits          [][]string
	Instructions        string
	currentPlugin       *plane.Isolate
	nested              bool
	notifying           bool
	toolCall            wire.Block
	toolMessageID       string
	toolStarted         func()
	toolAdmitted        func()
	toolBatchSize       int
	modelContext        int
	toolPreflight       *toolPreflight
	turnEvents          *toolEvents
	turnWork            *turnWork
	promptDriver        *promptDriver
	reportSettled       chan struct{}
	modelResponseDone   chan struct{}
	lockReplyCommit     func(string) func()
	unlockReplyCommit   func()
	toolResultPublished <-chan struct{}
	livePermissionMode  func() string
	permissionCeiling   string
	denyAgentSpawn      bool
	writeRootsNarrowed  bool
	fork                *Scope
	Session             Session
	Config              Config
	Approve             Approve
	Emit                func(Update)
	Root                string
	ParentTool          string
	Depth               int
	turnRoot            *scopeTurnRoot
	state               *scopeState
	livePlugins         *atomic.Pointer[pluginSet]
	pluginSnapshot      *pluginSet
	activity            *sessionActivity
}

type scopeTurnRoot struct {
	id    string
	depth int
}

type scopeState struct {
	pluginState   map[string]string
	park          wire.Object
	reads         map[string]cachedRead
	instructions  directoryInstructions
	reviewBlocks  reviewBlockCount
	mu            sync.Mutex
	tools         map[string]wire.Tool // Plugin and MCP activations keep names. Their definitions can change during a turn.
	toolOrder     []string
	promptTools   []wire.Tool
	promptPlugins *pluginSet
	parent        *scopeState // The turn that started this sub-agent.
	usage         Usage
	cost          float64
	turnFinished  bool
}

func (s Scope) workspacePath() string {
	cwd := s.Session.workspacePath()
	if s.Config.launchWorkspace != nil && (s.Session.ID == "" || cwd == "") {
		return *s.Config.launchWorkspace
	}
	return cwd
}

func (s Scope) workspaceDirectory() string {
	return s.Config.workspaceDirectory(s.Session.CWD, s.workspacePath())
}

func (s Scope) processDirectory() string {
	if s.workspacePath() == "" {
		return ""
	}
	return s.workspaceDirectory()
}

func (s Scope) addUsage(usage Usage, cost float64) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	if !s.state.turnFinished {
		s.state.usage.add(usage)
		s.state.cost += cost
	}
}

func (s Scope) addResponseUsage(res wire.Response) {
	if t := s.task; t != nil {
		t.mu.Lock()
		t.tokens += res.InputTokens + res.OutputTokens
		t.cost += res.Cost
		t.mu.Unlock()
	}
	s.addUsage(Usage{Input: res.InputTokens, Output: res.OutputTokens, CacheRead: res.CacheRead}, res.Cost)
}

func (s Scope) finishUsage(r *Result) {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	r.Usage, r.Cost = s.state.usage, s.state.cost
	s.state.turnFinished = true
}

func (s Scope) completeTurn(r *Result, publish func()) {
	defer s.releaseModelResponse()
	if s.turnEvents != nil {
		done := make(chan struct{})
		s.turnEvents.enqueue(func() {
			if s.state != nil {
				s.finishUsage(r)
			}
			publish()
			close(done)
		})
		<-done
		return
	}
	publish()
}

func (s *Scope) releaseModelResponse() {
	if s.modelResponseDone != nil {
		close(s.modelResponseDone)
		s.modelResponseDone = nil
	}
}

func (s *Scope) holdReplyCommit() {
	if s.lockReplyCommit != nil {
		// Ada commits an accepted reply before handling the next session command.
		s.unlockReplyCommit = s.lockReplyCommit(s.Session.ID)
	}
}

func (s *Scope) releaseReplyCommit() {
	if s.unlockReplyCommit != nil {
		s.unlockReplyCommit()
		s.unlockReplyCommit = nil
	}
}

func (s Scope) budgetCost() float64 {
	if t := s.task; t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		return t.cost
	}
	var cost float64
	for turn := s.state; turn != nil; turn = turn.parent {
		turn.mu.Lock()
		if !turn.turnFinished {
			cost += turn.cost
		}
		turn.mu.Unlock()
	}
	return cost
}

func (s Scope) pluginSet() *pluginSet {
	if s.livePlugins != nil {
		return s.livePlugins.Load()
	}
	return s.pluginSnapshot
}

func (s Scope) withPluginSnapshot() Scope {
	s.pluginSnapshot = s.pluginSet()
	s.livePlugins = nil
	return s
}

func (s Scope) plugins() []*plane.Isolate {
	if set := s.pluginSet(); set != nil {
		return set.livePlugins()
	}
	return nil
}

func (s Scope) skills() []Skill {
	if set := s.pluginSet(); set != nil {
		return set.skills
	}
	return nil
}

func (s Scope) toolOrigin() string {
	if s.currentPlugin != nil {
		return "plugin"
	}
	if s.nested {
		return "codemode"
	}
	return "loop"
}

func (s Scope) turnRootID() string {
	if s.turnRoot != nil {
		return s.turnRoot.id
	}
	return s.Root
}

func (s Scope) turnDepth() int {
	if s.turnRoot != nil {
		return s.Depth - s.turnRoot.depth
	}
	return s.Depth
}

func (s Scope) eventAddress() (root, parent, agent string, depth int) {
	return s.turnRootID(), s.Session.ParentSession, s.Session.Agent, s.turnDepth()
}

func (s Scope) Update(u Update) {
	u.SessionID = s.Session.ID
	u.RootSessionID, u.ParentSessionID, u.Agent, u.Depth = s.eventAddress()
	if u.Depth > 0 {
		u.ParentToolID = s.ParentTool
	}
	u.innerTool = s.nested
	if !s.nested && (u.Kind == "tool_call" || u.Kind == "tool_result") {
		u.toolMessageID = s.toolMessageID
	}
	u.BackgroundReport = s.reportTurn
	if s.Emit != nil {
		if s.Config.env != nil || s.Config.secrets != nil {
			u.Text = s.redact(u.Text)
		}
		s.Emit(u)
	}
}

func (s Scope) redact(text string) string {
	return s.Config.Redact(text)
}

func (s Scope) toolReady() {
	if s.toolStarted != nil {
		s.toolStarted()
	}
}

func (s Scope) releaseToolPreflight() {
	if p := s.toolPreflight; p != nil {
		p.release()
	}
}

func (s *Scope) promptScope() *Scope {
	for s.fork != nil {
		s = s.fork
	}
	return s
}

func (s Scope) offersAgent() bool {
	parent := s.promptScope()
	return parent.Config.Subagents != false && parent.Depth < parent.Config.SubagentDepth && !parent.denyAgentSpawn
}

func (s Scope) scopedTools() bool { return s.Depth > 0 || s.profileName != "" }

func (s Scope) permissionMode() string {
	mode := s.Config.PermissionMode
	if s.livePermissionMode != nil {
		if selected := s.livePermissionMode(); selected != "" {
			mode = selected
		}
	}
	return stricterPermissionMode(mode, s.permissionCeiling)
}
