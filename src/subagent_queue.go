package ada

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
)

type agentPhase string

const (
	agentQueued        agentPhase = "queued"
	agentRunning       agentPhase = "running"
	agentDone          agentPhase = "done"
	agentReportPending agentPhase = "report_pending"
)

// The scheduler owns state and tasks under Kernel.mu. Closing ready admits one child.
type agentJob struct {
	ctx             context.Context
	cancel          context.CancelFunc
	session         string
	parentSession   string
	parentTurn      *scopeState
	ready           chan struct{}
	startAnnounced  chan struct{}
	startAfter      <-chan struct{}
	reportBefore    *reportAdmission
	resultPublished <-chan struct{}
	promptDriver    *promptDriver
	firstStep       chan func()
	state           agentPhase
	tasks           []string
	profile         string
	description     string
	background      bool
}

func (job *agentJob) finished() bool {
	return job.state == agentDone || job.state == agentReportPending
}

func (k *Kernel) scheduleAgentsLocked(completed *agentJob, admission *reportAdmission) []*agentJob {
	defer func() {
		if admission != nil {
			close(admission.childYielded)
		}
	}()
	if k.ctx.Err() != nil {
		return nil
	}
	var admitted []*agentJob
	for len(k.agentQueue) != 0 && k.activeAgents < k.agentLimit {
		job := k.agentQueue[0]
		// The child's first event must follow any workspace and history changes from rewind.
		if k.rewinds[job.session] != nil && job.ctx.Err() == nil {
			break
		}
		k.agentQueue[0] = nil
		k.agentQueue = k.agentQueue[1:]
		if job.ctx.Err() == nil {
			job.state = agentRunning
			k.activeAgents++
			if completed != nil && job.parentTurn == completed.parentTurn {
				if admission != nil {
					job.reportBefore = admission
					admission = nil
				} else if job.resultPublished != nil {
					job.startAfter = completed.resultPublished
				}
			}
			if completed != nil && completed.promptDriver != nil && completed.resultPublished != nil && !completed.background && job.background && job.parentSession == completed.session {
				// Like a newly detached agent, this agent starts its model step after the tool result.
				job.firstStep = make(chan func())
			}
			admitted = append(admitted, job)
			close(job.ready)
		}
	}
	return admitted
}

func (k *Kernel) agentState(id string) agentPhase {
	k.mu.Lock()
	defer k.mu.Unlock()
	if job := k.agentJobs[id]; job != nil && !job.finished() {
		return job.state
	}
	return agentDone
}

// StopAgents cancels matching active or queued children. An empty target or "all" matches every child.
func (k *Kernel) StopAgents(parent, target string) int {
	if parent == "" {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	stopped := 0
	for id, job := range k.agentJobs {
		if job.parentSession != parent || job.finished() || job.ctx.Err() != nil {
			continue
		}
		if target != "all" && !strings.HasPrefix(id, target) {
			continue
		}
		job.cancel()
		stopped++
	}
	return stopped
}

func (k *Kernel) updateLiveAgent(parentID, id, task string, stop bool) (ToolResult, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	job := k.agentJobs[id]
	if job == nil || job.parentSession != parentID {
		return ToolResult{}, false
	}
	if stop {
		job.cancel()
		return ToolResult{Content: "Stopping agent " + id + "; its partial report will follow.", source: "agent:"}, true
	}
	if task == "" {
		return failure(errors.New("task is required (or stop: true)")), true
	}
	if job.finished() {
		return failure(errors.New("that agent has finished; its report is on its way")), true
	}
	job.tasks = append(job.tasks, task)
	return ToolResult{Content: "Sent to agent " + id + "; it sees the message at its next step.", source: "agent:"}, true
}

func (k *Kernel) takeSteering(id string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if job := k.agentJobs[id]; job != nil {
		tasks := job.tasks
		job.tasks = nil
		return tasks
	}
	return nil
}

func (k *Kernel) releaseAgentSlot(job *agentJob, activity *sessionActivity, hasSlot bool, admission *reportAdmission) backgroundStart {
	k.mu.Lock()
	if hasSlot {
		k.activeAgents--
	} else {
		k.agentQueue = slices.DeleteFunc(k.agentQueue, func(waiting *agentJob) bool { return waiting == job })
	}
	if !job.background {
		delete(k.agentJobs, job.session)
	}
	admitted := k.scheduleAgentsLocked(job, admission)
	activity.finishing--
	k.advanceSessionLocked(job.session, nil)
	k.mu.Unlock()
	// A queued child announces its start before the previous child returns its tool result.
	var detached []*agentJob
	for _, next := range admitted {
		select {
		case <-next.startAnnounced:
		case <-k.ctx.Done():
			return nil
		}
		if next.firstStep != nil {
			detached = append(detached, next)
		}
	}
	return startQueuedBackground(detached)
}

func startQueuedBackground(jobs []*agentJob) backgroundStart {
	if len(jobs) == 0 {
		return nil
	}
	return func(yield func()) {
		var arrived sync.WaitGroup
		arrived.Add(len(jobs))
		resume := make(chan struct{})
		for _, job := range jobs {
			select {
			case job.firstStep <- func() {
				arrived.Done()
				<-resume
			}:
			case <-job.ctx.Done():
				arrived.Done()
			}
		}
		go func() {
			arrived.Wait()
			if yield != nil {
				yield()
			}
			close(resume)
		}()
	}
}
