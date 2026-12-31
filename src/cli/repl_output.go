package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

type replyState uint8

const (
	replyIdle replyState = iota
	replyRendering
	replyThinking
	replyPlainPartial // Redirected stdout still needs a newline.
)

type lineClient struct {
	mu                   sync.Mutex
	out, activity        io.Writer
	tty                  bool
	interactiveQuestions bool
	reply                replyState
	markdown             markdownRenderer
	styles               terminalStyleFilter
	tools                []toolPreview
}

func newLineClient(out, activity io.Writer) *lineClient {
	client := &lineClient{out: out, activity: activity}
	if isTerminal(out) {
		client.tty = true
		if terminal, ok := activity.(*os.File); ok {
			client.markdown.measureWidth = func() int {
				width, _, _ := term.GetSize(int(terminal.Fd()))
				return width
			}
		}
	}
	return client
}

func terminalPrompt(ctx context.Context, k *ada.Kernel, id string, p ada.Prompt) (ada.Result, error) {
	p.DirectReportsOnly = true
	return k.Prompt(ctx, id, p)
}

func (c *lineClient) steer(k *ada.Kernel, id, text string) error {
	err := k.Steer(id, text)
	if err != nil && !errors.Is(err, ada.ErrNoActiveTask) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.beforeActivity()
		fmt.Fprintln(c.activity, "ada:", plain(k.Config.Redact(err.Error())))
	}
	return err
}

// Acknowledge guidance between replies so it never splits a streaming line.
func (c *lineClient) showGuidance(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeActivity()
	fmt.Fprintln(c.activity, c.style(guidanceMarker, terminalDim), lineLabel(text, 120))
}

func (c *lineClient) turn(ctx context.Context, k *ada.Kernel, id string, p ada.Prompt, in *os.File, editor *lineEditor) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	finished := false
	started := time.Now()
	activity := c.activity
	var finishInput func()
	if editor != nil {
		if _, ok := c.activity.(promptWriter); ok {
			activity = editor.tty
		}
		if editor.browse != nil && len(p.Blocks) == 0 {
			editor.browse.remember(p.Text)
		}
		if c.tty {
			defer editor.startWait()()
		}
		input := runningInput{interrupt: stop}
		// Manual compaction returns after the summary, outside the model loop.
		if command, _ := splitCommand(p.Text); command != "/compact" {
			preview := new(guidancePreview)
			input.guidance = preview
			input.steer = func(text string) error {
				err := c.steer(k, id, text)
				if err == nil {
					editor.previewGuidance(preview, k.Config.Redact(text))
				}
				return err
			}
			p.OnSteer = func(text string) {
				editor.acknowledgeGuidance(preview)
				c.showGuidance(text)
			}
		}
		p.OnTask = onTaskRunning(func() { finishInput = editor.collect(ctx, input) })
	}
	p.Question = cliQuestion(in, activity, stop, editor)
	c.interactiveQuestions = p.Question != nil
	unsubscribe := k.Subscribe(func(update ada.Update) {
		if update.SessionID == "" {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if !finished && !update.BeforeTurnStart && (update.Kind != "error" || update.ParentSessionID != "") {
			c.emit(update)
		} else if update.Kind == "notice" {
			c.beforeActivity()
			printNotice(c.activity, update)
		}
	})
	defer unsubscribe()
	result, err := terminalPrompt(ctx, k, id, p)
	if finishInput != nil {
		finishInput()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	finished = true
	if editor != nil && editor.browse != nil && result.Text != "" && !result.IsError {
		if len(result.Text) <= 1<<20 {
			editor.browse.reply = k.Config.Redact(result.Text)
		} else {
			editor.browse.reply = "Reply exceeds 1 MiB. Use the terminal scrollback to review it."
		}
	}
	c.endTurn()
	if err != nil {
		fmt.Fprintf(c.activity, "\x1b[31merror: %s\x1b[0m\n", ada.Redact(err.Error()))
	}
	if result.Stop == "cancelled" || errors.Is(err, context.Canceled) {
		fmt.Fprintln(c.activity, "\x1b[33m[cancelled]\x1b[0m")
	}
	model := lineModelConfig(k.Config).Model
	fmt.Fprintf(c.activity, "\x1b[2m%s\x1b[0m\n", turnSummary(model, result, time.Since(started)))
	terminalStatus(activity).finish(result, err)
	return err
}

func turnSummary(model string, r ada.Result, elapsed time.Duration) string {
	return fmt.Sprintf("%s · %d %s · %s%s", model, r.Steps, stepLabel(r.Steps), turnDuration(elapsed), usageLabel(r))
}

func turnDuration(elapsed time.Duration) string {
	t := (max(elapsed.Milliseconds(), 0) + 50) / 100
	if t < 600 {
		return fmt.Sprintf("%d.%ds", t/10, t%10)
	}
	seconds := t / 10
	days, hours, minutes, rest := seconds/86_400, seconds/3_600%24, seconds/60%60, seconds%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh%dm%ds", hours, minutes, rest)
	case minutes > 0:
		return fmt.Sprintf("%dm%ds", minutes, rest)
	default:
		return fmt.Sprintf("%ds", rest)
	}
}

func (c *lineClient) endLine() {
	switch c.reply {
	case replyRendering:
		tail, midLine := c.markdown.finish()
		fmt.Fprint(c.out, c.styles.feed(tail))
		if midLine {
			fmt.Fprintln(c.out)
		}
	case replyThinking:
		fmt.Fprintln(c.activity, terminalReset)
	case replyPlainPartial:
		fmt.Fprintln(c.out)
	default:
		return
	}
	c.reply, c.styles = replyIdle, terminalStyleFilter{}
}

// Redirected replies must stay continuous when stderr receives a notice.
func (c *lineClient) beforeActivity() {
	if c.tty {
		c.endLine()
	}
}

func (c *lineClient) style(text, sgr string) string {
	if c.tty {
		return sgr + text + terminalReset
	}
	return text
}

type toolPreview struct {
	session, id    string
	header, result string
}

// Show the first call immediately. Later results can arrive in any order.
func (c *lineClient) flushTools(final bool) {
	for len(c.tools) > 0 {
		tool := &c.tools[0]
		if tool.header != "" {
			fmt.Fprint(c.activity, tool.header)
			tool.header = ""
		}
		if tool.result == "" && !final {
			return
		}
		fmt.Fprint(c.activity, tool.result)
		c.tools = c.tools[1:]
	}
	c.tools = nil
}

func (c *lineClient) endTurn() {
	c.endLine()
	c.flushTools(true)
}

func (c *lineClient) resultPreview(u ada.Update) string {
	body := strings.SplitN(strings.Trim(ada.TaintBody(u.Text), terminalWhitespace), "\n", 4)
	color := terminalDim
	if u.IsError {
		color = "\x1b[31m"
	}
	var out strings.Builder
	for _, line := range body[:min(len(body), 3)] {
		fmt.Fprintln(&out, c.style("  ⎿ "+lineLabel(line, 140), color))
	}
	if len(body) == 4 {
		overflow := strings.Count(body[3], "\n") + 1
		fmt.Fprintln(&out, c.style(fmt.Sprintf("  ⎿ … %d more lines", overflow), terminalDim))
	}
	return out.String()
}

func (c *lineClient) emit(u ada.Update) {
	if u.Depth > 0 {
		c.agentActivity(u)
		return
	}
	switch u.Kind {
	case "text":
		if c.reply == replyThinking {
			c.endLine()
		}
		if c.tty {
			fmt.Fprint(c.out, c.styles.feed(c.markdown.feed(u.Text)))
			c.reply = replyRendering
		} else if u.Text != "" {
			fmt.Fprint(c.out, u.Text)
			c.reply = replyPlainPartial
			if strings.HasSuffix(u.Text, "\n") {
				c.reply = replyIdle
			}
		}
	case "thinking":
		if c.tty {
			if c.reply != replyThinking {
				c.endLine()
				fmt.Fprint(c.activity, "\x1b[2;3m")
				c.reply = replyThinking
			}
			fmt.Fprint(c.activity, c.styles.feed(u.Text))
		}
	case "tool_call":
		c.endLine()
		if c.interactiveQuestions && u.ToolName == "ask_user" {
			return
		}
		header := fmt.Sprintf("%s %s %s\n", c.style("●", terminalAccent), c.style(lineLabel(u.ToolName, 100), terminalBold), c.style(lineLabel(u.Text, 120), terminalDim))
		c.tools = append(c.tools, toolPreview{session: u.SessionID, id: u.ToolID, header: header})
		c.flushTools(false)
	case "tool_result":
		if c.interactiveQuestions && u.ToolName == "ask_user" && !u.IsError {
			return
		}
		c.beforeActivity()
		result := c.resultPreview(u)
		for i := range c.tools {
			tool := &c.tools[i]
			if tool.session == u.SessionID && tool.id == u.ToolID && tool.result == "" {
				tool.result = result
				c.flushTools(false)
				return
			}
		}
		// A rejected call may have no start event.
		header := fmt.Sprintf("%s %s\n", c.style("●", terminalAccent), c.style(lineLabel(u.ToolName, 100), terminalBold))
		c.tools = append(c.tools, toolPreview{header: header, result: result})
		c.flushTools(false)
	case "notice":
		c.beforeActivity()
		fmt.Fprintln(c.activity, c.style("["+plain(u.Text)+"]", "\x1b[33m"))
	case "error":
		c.beforeActivity()
		fmt.Fprintln(c.activity, c.style("error: "+plain(u.Text), "\x1b[31m"))
	case "turn_end":
		c.endTurn()
	}
}

func (c *lineClient) agentActivity(u ada.Update) {
	var line string
	switch u.Kind {
	case "agent_start":
		line = fmt.Sprintf("%s %s %s", c.style("◆", "\x1b[35m"), c.style(u.Agent, terminalBold), c.style(lineLabel(u.Text, 100)+" · "+u.SessionID, terminalDim))
	case "tool_call":
		line = c.style(fmt.Sprintf("  %s: %s %s", u.Agent, lineLabel(u.ToolName, 100), lineLabel(u.Text, 100)), terminalDim)
	case "agent_end":
		line = c.style(fmt.Sprintf("  %s done: %s · %s tokens · $%s", u.Agent, plain(u.Text), ada.HumanTokens(u.TokensIn+u.TokensOut), ada.FormatDecimal(u.Cost, 2)), terminalDim)
	case "agent_status", "notice":
		line = c.style("  "+u.Agent+": "+plain(u.Text), terminalDim)
	case "error":
		line = c.style("  "+u.Agent+": error: "+plain(u.Text), "\x1b[31m")
	default:
		return
	}
	c.beforeActivity()
	fmt.Fprintln(c.activity, strings.Repeat("  ", min(u.Depth, 4))+line)
}

func lineLabel(text string, limit int) string {
	text, _, _ = strings.Cut(plain(text), "\n")
	return ansi.Truncate(text, limit, "")
}
