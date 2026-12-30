package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

func (opt options) oneShotPrompt(k *ada.Kernel) (ada.Prompt, error) {
	p := ada.Prompt{Text: opt.prompt, Recover: opt.recover}
	for _, f := range opt.images {
		block, err := ada.ImageFileAt(k.CWD, f)
		if err != nil {
			return p, err
		}
		p.Blocks = append(p.Blocks, block)
	}
	for _, file := range opt.files {
		block, err := ada.Attachment(k.CWD, file)
		if err != nil {
			// Ada's file lookup on macOS reports a non-directory path component as missing.
			if runtime.GOOS == "darwin" && errors.Is(err, syscall.ENOTDIR) {
				err = os.ErrNotExist
			}
			return p, ada.FileError("attach", file, err)
		}
		p.Blocks = append(p.Blocks, block)
	}
	return p, nil
}

func (o *options) readInput(in *os.File, cwd string) error {
	if o.recover || o.interactive || o.inline {
		return nil
	}
	if o.promptFile != "" {
		text, err := readPromptFile(in, cwd, o.promptFile)
		if err != nil {
			return err
		}
		o.prompt = text
		return nil
	}
	if in != nil {
		info, err := in.Stat()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() || info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
			text, err := readPrompt(in, cwd, "-", o.prompt != "")
			if err != nil {
				return err
			}
			if o.prompt == "" {
				o.prompt = text
			} else if text != "" {
				o.prompt += "\n\n" + text
			}
		}
	}
	if o.prompt == "" && (o.output != "text" || len(o.images)+len(o.files) != 0) {
		return errors.New("provide a prompt as text, with -p, --prompt-file or on stdin")
	}
	return nil
}

func readPromptFile(in io.Reader, cwd, path string) (string, error) {
	return readPrompt(in, cwd, path, false)
}

func readPrompt(in io.Reader, cwd, path string, optional bool) (string, error) {
	const limit = 16 << 20
	maxBytes := limit
	source := "prompt from stdin"
	if path != "-" {
		f, err := os.Open(ada.HostWorkspacePath(cwd, path))
		if err != nil {
			return "", ada.FileError("read prompt file", path, err)
		}
		defer f.Close()
		in = f
		source = "prompt file " + path
		// Ada's file reader rejects a file right at the limit, while stdin accepts it.
		maxBytes--
	}
	data, err := io.ReadAll(io.LimitReader(in, int64(maxBytes)+1))
	if err != nil {
		if path == "-" {
			return "", errors.New("cannot read prompt from stdin")
		}
		return "", ada.FileError("read prompt file", path, err)
	}
	if len(data) > maxBytes {
		return "", fmt.Errorf("%s exceeds %d MiB limit", source, limit>>20)
	}
	text := string(data)
	if strings.Trim(text, terminalWhitespace) == "" {
		if optional {
			return "", nil
		}
		return "", fmt.Errorf("%s is empty", source)
	}
	return strings.TrimRight(text, "\r\n"), nil
}

func printNotice(out io.Writer, u ada.Update) {
	if u.IsError {
		fmt.Fprintln(out, "error:", plain(u.Text))
		return
	}
	fmt.Fprintf(out, "[%s]\n", plain(u.Text))
}

// Start the input reader once the task can accept steering. Resuming after
// a question or approval also reports "running".
func onTaskRunning(start func()) func(string) {
	once := sync.OnceFunc(start)
	return func(phase string) {
		if phase == "running" {
			once()
		}
	}
}

func readSteering(k *ada.Kernel, id string, in io.Reader, stderr io.Writer) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, ada.MaxSteerBytes+2)
	for scanner.Scan() {
		if err := k.Steer(id, scanner.Text()); err != nil {
			fmt.Fprintln(stderr, "ada:", err)
			return
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(stderr, "ada:", err)
	}
}

func oneShot(ctx context.Context, k *ada.Kernel, id string, p ada.Prompt, opt options, in *os.File, out, stderr io.Writer) int {
	format, ephemeral := opt.output, opt.noSave
	var err error
	var r ada.Result
	if format == "text" {
		status := terminalStatus(stderr)
		status.report("working")
		defer func() { status.finish(r, err) }()
	}
	if id == "" {
		id, err = newPromptSession(ctx, k, p)
	}
	if opt.steerStdin {
		p.OnTask = onTaskRunning(func() { go readSteering(k, id, in, stderr) })
	}
	// The one-shot summary names the session model even when the command pins a model.
	model := k.Config.Model
	client := newLineClient(out, stderr)
	var jsonLine bytes.Buffer
	enc := json.NewEncoder(&jsonLine)
	enc.SetEscapeHTML(false)
	// A later result cannot make up for a missing event in the stream.
	stream := commandOutput{Writer: out}
	emitJSON := func(value any) {
		if stream.err != nil {
			return
		}
		jsonLine.Reset()
		if stream.err = enc.Encode(value); stream.err == nil {
			io.WriteString(&stream, wire.EscapeJSONControls(jsonLine.String()))
		}
	}
	var printMu sync.Mutex
	finished := false
	if format == "text" && p.OnTask == nil {
		p.Approve = cliApproval(in, stderr)
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		p.Question = cliQuestion(in, stderr, cancel, nil)
		client.interactiveQuestions = p.Question != nil
	}
	p.Emit = func(u ada.Update) {
		printMu.Lock()
		defer printMu.Unlock()
		if finished || u.BeforeTurnStart {
			return
		}
		if format == "stream-json" {
			emitJSON(streamEvent(u))
		}
		if format == "text" && (u.Kind != "error" || u.ParentSessionID != "") {
			client.emit(u)
		}
	}
	if format != "json" {
		unsubscribe := k.SubscribeNotices(p.Emit)
		defer unsubscribe()
	}
	if err == nil {
		r, err = terminalPrompt(ctx, k, id, p)
	}
	if err != nil && r.Type == "" {
		message := err.Error()
		if errors.Is(err, ada.ErrBusy) {
			message = "a turn is already running on this session"
		}
		r = ada.Result{Type: "result", Session: id, Stop: "error", IsError: true, Error: k.Config.Redact(message)}
	}
	// Account model discovery can resolve the session's alias during its first turn.
	if resolved, ok := ada.ResolveModel(k.Config, model); ok && resolved == r.Model {
		model = resolved
	}
	notificationsDone := k.DrainNotificationShells()
	defer func() {
		select {
		case <-notificationsDone:
		case <-ctx.Done():
		}
	}()
	printMu.Lock()
	defer printMu.Unlock()
	finished = true
	if format != "text" {
		if !strings.HasPrefix(model, "router/") && len(k.Config.Routes.Fallback) == 0 && k.Config.Routes.Vision == "" && k.Config.Task.Profile == "" {
			r.Model = model
		}
		emitJSON(struct {
			ada.Result
			Cost json.Number `json:"cost_usd"`
		}{Result: r, Cost: decimalJSON(r.Cost)})
		if stream.err != nil {
			return outputStatus(stderr, "error:", stream.err)
		}
	} else {
		client.endTurn()
		if err != nil {
			fmt.Fprintln(stderr, "ada:", r.Error)
			return 1
		}
		label := "session " + id
		if ephemeral {
			label = "ephemeral"
		}
		fmt.Fprintf(stderr, "\x1b[2m[%s · %s · %s · %d %s%s]\x1b[0m\n", model, label, r.Stop, r.Steps, stepLabel(r.Steps), usageLabel(r))
	}
	if err != nil {
		return 1
	}
	if r.Stop == "cancelled" {
		return 130
	}
	return 0
}

type streamUsage struct {
	Input  int `json:"input_tokens"`
	Output int `json:"output_tokens"`
}

type streamUpdate struct {
	Type            string          `json:"type"`
	SessionID       string          `json:"session_id"`
	Text            string          `json:"text,omitempty"`
	ToolID          string          `json:"tool_id,omitempty"`
	ToolName        string          `json:"tool_name,omitempty"`
	Input           json.RawMessage `json:"input,omitempty"`
	IsError         bool            `json:"is_error,omitempty"`
	ParentSessionID string          `json:"parent_session_id,omitempty"`
	Agent           *string         `json:"agent,omitempty"`
	MessageID       string          `json:"message_id,omitempty"`
	Usage           *streamUsage    `json:"usage,omitempty"`
	Cost            json.Number     `json:"cost_usd,omitempty"`
}

func streamEvent(u ada.Update) streamUpdate {
	event := streamUpdate{
		Type: u.Kind, SessionID: u.SessionID, Text: u.Text, ToolID: u.ToolID,
		ToolName: u.ToolName, IsError: u.IsError, MessageID: u.MessageID,
	}
	if u.ParentSessionID != "" {
		event.ParentSessionID, event.Agent = u.ParentSessionID, &u.Agent
	}
	if u.Kind == "tool_call" && u.Raw != "" {
		event.Input = json.RawMessage(u.Raw)
		if !json.Valid(event.Input) {
			event.Input = json.RawMessage("{}")
		}
	}
	if u.Kind == "turn_end" || u.Kind == "agent_end" {
		event.Usage = &streamUsage{Input: u.TokensIn, Output: u.TokensOut}
		event.Cost = decimalJSON(u.Cost)
	}
	return event
}

func decimalJSON(value float64) json.Number {
	return json.Number(strconv.FormatFloat(value, 'f', -1, 64))
}

func usageLabel(r ada.Result) string {
	if r.Usage.Input == 0 && r.Usage.Output == 0 {
		return ""
	}
	out := " · " + ada.HumanTokens(r.Usage.Input) + " in / " + ada.HumanTokens(r.Usage.Output) + " out"
	if r.Usage.CacheRead > 0 && r.Usage.Input > 0 {
		out += fmt.Sprintf(" · %d%% cached", 100*r.Usage.CacheRead/r.Usage.Input)
	}
	if r.Cost > 0 {
		out += " · $" + ada.FormatDecimal(r.Cost, 4)
	}
	return out
}
