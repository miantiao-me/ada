package ada

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/miantiao-me/ada/src/wire"
	"github.com/smallnest/ringbuffer"
)

type tailBuffer struct {
	mu      sync.Mutex
	data    []byte // After overflow this backs the full ring. len(data) always counts unread bytes.
	ring    *ringbuffer.RingBuffer
	dropped int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	const limit = 4 << 20
	free := limit - len(b.data)
	if len(p) <= free {
		b.data = append(b.data, p...)
		return len(p), nil
	}
	if b.ring == nil {
		// Small jobs pay only for their output. Reuse the slice on the first overflow.
		data := slices.Grow(b.data, free)[:limit]
		ring := ringbuffer.NewBuffer(data).SetOverwrite(true)
		if len(p) < limit {
			if _, err := ring.Write(b.data); err != nil {
				return 0, err
			}
		}
		b.data, b.ring = data, ring
	}
	b.dropped += len(p) - free
	return b.ring.Write(p)
}

// snapshot returns unread bytes in order while the caller holds mu.
func (b *tailBuffer) snapshot() []byte {
	if b.ring != nil {
		return b.ring.Bytes(nil)
	}
	return b.data
}

// consume removes the snapshot read by a poll. Writers may have appended
// more output or evicted some or all of the snapshot during filtering.
func (b *tailBuffer) consume(ctx context.Context, n int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	skip := max(0, n-b.dropped)
	if skip == len(b.data) {
		b.data = nil
	} else if b.ring != nil {
		// Copy only what arrived during filtering, even when it wraps.
		tail := make([]byte, len(b.data)-skip)
		if _, err := b.ring.PeekAt(skip, tail); err != nil {
			return err
		}
		b.data = tail
	} else {
		b.data = b.data[skip:]
	}
	b.ring = nil
	b.dropped = max(0, b.dropped-n)
	return nil
}

// shellCapture keeps the start of a foreground command when its tail overflows.
type shellCapture struct {
	head, tail []byte
	skipped    int
}

func (c *shellCapture) Write(p []byte) (int, error) {
	const half = 2 << 20
	n := min(len(p), half-len(c.head))
	c.head = append(c.head, p[:n]...)
	c.tail = append(c.tail, p[n:]...)
	if len(c.tail) > 2*half {
		drop := len(c.tail) - half
		c.skipped += drop
		copy(c.tail, c.tail[drop:])
		c.tail = c.tail[:half]
	}
	return len(p), nil
}

func (c *shellCapture) String() string {
	if c.skipped == 0 {
		return string(c.head) + string(c.tail)
	}
	head, tail := c.head, c.tail
	// Either edge of the gap can fall inside a multi-byte rune.
	for i := max(0, len(head)-utf8.UTFMax+1); i < len(head); i++ {
		if !utf8.FullRune(head[i:]) {
			head = head[:i]
			break
		}
	}
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
	}
	skipped := c.skipped + len(c.head) - len(head) + len(c.tail) - len(tail)
	return fmt.Sprintf("%s\n[… %d bytes of output not kept …]\n%s", head, skipped, tail)
}

type shellJob struct {
	owner   string
	command string
	cancel  context.CancelFunc
	done    chan struct{}
	poll    sync.Mutex // Serialize readers without blocking output or stop during filtering.
	buf     tailBuffer
	// The buffer mutex also guards status changes so output and status are read together.
	code   int
	status string
	killed bool
}

func (j *shellJob) summary() string {
	if j.status == "exited" {
		return fmt.Sprintf("exited %d", j.code)
	}
	return j.status
}

func (j *shellJob) stop() bool {
	j.buf.mu.Lock()
	defer j.buf.mu.Unlock()
	if j.status != "running" {
		return false
	}
	j.killed = true
	j.cancel()
	return true
}

var errShellTimeout = errors.New("shell timeout")

func (k *Kernel) bash(ctx context.Context, s Scope, command string, extra []string, ms int, background bool) ToolResult {
	var shellCtx context.Context
	var cancel context.CancelFunc
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	parent := ctx
	if background {
		parent = k.ctx
	} else if ms <= 0 {
		ms = cmp.Or(s.Config.BashTimeout, 120000)
	}
	if ms > 0 {
		ms = min(ms, 1_800_000)
		shellCtx, cancel = context.WithTimeoutCause(parent, time.Duration(ms)*time.Millisecond, errShellTimeout)
	} else {
		shellCtx, cancel = context.WithCancel(parent)
	}

	cfg := s.Config
	var temp string
	if s.readOnlyShell() {
		var err error
		temp, err = os.MkdirTemp("", "ada-shell-")
		if err != nil {
			cancel()
			return failure(err)
		}
		cfg.WriteRoots = nil
		cfg.Sandbox = "require"
		extra = nil
	}
	cleanup := func() {
		cancel()
		if temp != "" {
			_ = os.RemoveAll(temp)
		}
	}
	name, args, _ := s.Config.env.shellLine(command)
	cmd, err := sandboxCommand(shellCtx, cfg, s.processDirectory(), extra, temp, name, args...)
	if err != nil {
		cleanup()
		return failure(shellStartError(err))
	}
	configureProcess(cmd)
	read, write, err := os.Pipe()
	if err != nil {
		cleanup()
		return failure(err)
	}
	cmd.Stdout, cmd.Stderr = write, write
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		err := kill()
		_ = read.Close()
		return err
	}
	failStart := func(err error) ToolResult {
		_ = write.Close()
		_ = read.Close()
		cleanup()
		if errors.Is(err, context.Canceled) {
			return shellResult("", context.Canceled, -1, ms, 0)
		}
		return failure(err)
	}
	wait := func(out io.Writer) error {
		_ = write.Close()
		defer read.Close()
		// A descendant may still write after the shell exits. Keep the command's
		// cancellation active until that pipe is drained or closed by Cancel.
		_, readErr := io.Copy(out, read)
		return errors.Join(cmd.Wait(), readErr)
	}
	if !background {
		var output shellCapture
		if err := cmd.Start(); err != nil {
			return failStart(shellStartError(err))
		}
		defer cleanup()
		started := time.Now()
		err := wait(&output)
		return shellResult(output.String(), context.Cause(shellCtx), shellExitCode(err), ms, int(time.Since(started).Milliseconds()))
	}
	owner := s.turnRootID()
	if owner == "" {
		owner = s.Session.ID
	}
	job := &shellJob{
		owner: owner, command: command, cancel: cancel, done: make(chan struct{}),
		status: "running",
	}
	id, err := k.startShell(cmd, job)
	if err != nil {
		return failStart(err)
	}
	go func() {
		defer k.wg.Done()
		defer close(job.done)
		defer cleanup()
		err := wait(&job.buf)
		job.buf.mu.Lock()
		defer job.buf.mu.Unlock()
		job.code = shellExitCode(err)
		job.status = "exited"
		if context.Cause(shellCtx) == errShellTimeout {
			job.status = "timed out"
		} else if job.killed {
			job.status = "killed"
		}
	}()
	// The shell can exit before the turn records the tool activation.
	if err := k.activateTools(ctx, s, []wire.Tool{official().byName["bash_kill"].Tool, official().byName["bash_output"].Tool}); err != nil {
		job.stop()
		return failure(err)
	}
	return ToolResult{Content: fmt.Sprintf("Started background shell %s: %s\nAda stops this job on exit. Check output with bash_output {\"id\":\"%s\"} or stop it with bash_kill.", id, firstLine(command, 200), id)}
}

const maxShells = 16

func shellStartError(err error) error {
	return fmt.Errorf("failed to start shell: %w", processStartReason(err))
}

func (k *Kernel) startShell(cmd *exec.Cmd, job *shellJob) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.jobs) >= maxShells*2 {
		k.pruneShells()
	}
	running := 0
	for _, old := range k.jobs {
		select {
		case <-old.done:
		default:
			running++
		}
	}
	if running >= maxShells {
		return "", fmt.Errorf("too many background shells (%d running); stop one with bash_kill first", maxShells)
	}
	if err := cmd.Start(); err != nil {
		return "", shellStartError(err)
	}
	k.nextJob++
	id := fmt.Sprintf("sh_%d", k.nextJob)
	k.jobs[id] = job
	k.wg.Add(1)
	return id, nil
}

func (k *Kernel) pruneShells() {
	for _, id := range k.shellIDs("") {
		job := k.jobs[id]
		select {
		case <-job.done:
		default:
			continue
		}
		job.buf.mu.Lock()
		empty := len(job.buf.data) == 0
		job.buf.mu.Unlock()
		if empty {
			delete(k.jobs, id)
			if len(k.jobs) < maxShells*2 {
				return
			}
		}
	}
}

func shellExitCode(err error) int {
	if err == nil {
		return 0
	}
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return -1
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return exit.ExitCode()
}

func shellResult(out string, cause error, code, timeout, elapsed int) ToolResult {
	switch {
	case cause == errShellTimeout:
		return ToolResult{Content: fmt.Sprintf("%s\n[timed out after %d ms; process group killed]", out, timeout), IsError: true}
	case cause == context.DeadlineExceeded:
		return ToolResult{Content: out + "\n[parent deadline exceeded; process group killed]", IsError: true}
	case cause != nil:
		return ToolResult{Content: out + "\n[cancelled]", IsError: true}
	}
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	if elapsed >= 1000 {
		return ToolResult{Content: out + fmt.Sprintf("[exit code %d · %s]", code, shortDuration(elapsed)), IsError: code != 0}
	}
	return ToolResult{Content: out + fmt.Sprintf("[exit code %d]", code), IsError: code != 0}
}

func (k *Kernel) background(ctx context.Context, s Scope, name string, input wire.Object) ToolResult {
	id := wire.Str(input["id"])
	owner := s.turnRootID()
	if owner == "" {
		owner = s.Session.ID
	}
	k.mu.Lock()
	job := k.jobs[id]
	k.mu.Unlock()
	if job == nil || job.owner != owner {
		return failure(fmt.Errorf("no background shell %q", id))
	}
	if name == "bash_kill" {
		if !job.stop() {
			return failure(fmt.Errorf("%s is not running", id))
		}
		return ToolResult{Content: fmt.Sprintf("Stopping %s (%s)", id, firstLine(job.command, 120))}
	}
	var re *searchRegex
	if filter := wire.Str(input["filter"]); filter != "" {
		var err error
		re, err = compileSearchRegex(filter, false, false)
		if err != nil {
			return failure(errors.New("invalid filter regular expression"))
		}
	}
	if input["wait"] == true {
		select {
		case <-ctx.Done():
			return failure(ctx.Err())
		case <-job.done:
		}
	}
	job.poll.Lock()
	defer job.poll.Unlock()
	if err := ctx.Err(); err != nil {
		return failure(err)
	}
	job.buf.mu.Lock()
	text, dropped := string(job.buf.snapshot()), job.buf.dropped
	status, code := job.status, job.code
	job.buf.mu.Unlock()

	through := dropped + len(text)
	if dropped > 0 {
		for len(text) > 0 && !utf8.RuneStart(text[0]) {
			text = text[1:]
			dropped++
		}
	}
	if re != nil {
		var filtered strings.Builder
		for line := range strings.Lines(text) {
			if err := ctx.Err(); err != nil {
				return failure(err)
			}
			if re.match(strings.TrimSuffix(line, "\n")) {
				filtered.WriteString(line)
			}
		}
		text = filtered.String()
	}
	if err := job.buf.consume(ctx, through); err != nil {
		return failure(err)
	}
	// prepareToolResult redacts and saves the buffered output before previewing it.
	var out strings.Builder
	if dropped > 0 {
		fmt.Fprintf(&out, "[%d earlier bytes were dropped (buffer full)]\n", dropped)
	}
	if text == "" {
		text = "[no new output]"
	}
	out.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		out.WriteByte('\n')
	}
	switch status {
	case "running":
		fmt.Fprintf(&out, "[%s is running]", id)
	case "killed":
		fmt.Fprintf(&out, "[%s was killed]", id)
	case "timed out":
		fmt.Fprintf(&out, "[%s timed out]", id)
		return ToolResult{Content: out.String(), IsError: true}
	default:
		fmt.Fprintf(&out, "[%s exited with code %d]", id, code)
	}
	return ToolResult{Content: out.String()}
}

func (k *Kernel) ShellStatus(session, arg string, out io.Writer) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if id, ok := strings.CutPrefix(strings.Trim(arg, " \t\r\n"), "kill"); ok {
		id = strings.Trim(id, " \t\r\n")
		job := k.jobs[id]
		if job == nil || session != "" && job.owner != session {
			return fmt.Errorf("no background shell %q", id)
		}
		if !job.stop() {
			return fmt.Errorf("%s is not running", id)
		}
		fmt.Fprintf(out, "Stopping %s (%s)\n", id, firstLine(job.command, 120))
		return nil
	}
	ids := k.shellIDs(session)
	if len(ids) == 0 {
		fmt.Fprintln(out, "no background shells")
	}
	for _, id := range ids {
		job := k.jobs[id]
		job.buf.mu.Lock()
		fmt.Fprintf(out, "%s  %s  %d bytes unread  %s\n", id, job.summary(), len(job.buf.data), firstLine(job.command, 100))
		job.buf.mu.Unlock()
	}
	return nil
}

// shellIDs returns IDs in creation order. The caller holds k.mu.
func (k *Kernel) shellIDs(session string) []string {
	ids := make([]string, 0, len(k.jobs))
	for id, job := range k.jobs {
		if session == "" || job.owner == session {
			ids = append(ids, id)
		}
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
	})
	return ids
}
