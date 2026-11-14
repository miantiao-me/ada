package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

type lineClient struct {
	mu            sync.Mutex
	out, activity io.Writer
	tty           bool
	needsNewline  bool
	thinking      bool
	markdown      markdownRenderer
	styles        terminalStyleFilter
	lastTool      string
}

func newLineClient(out, activity io.Writer) *lineClient {
	client := &lineClient{out: out, activity: activity}
	if f, ok := out.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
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
	c.endThinking()
	if c.needsNewline {
		fmt.Fprintln(c.out)
		c.needsNewline = false
	}
}

func (c *lineClient) endThinking() {
	c.finishMarkdown()
	c.stopThinking()
}

func (c *lineClient) finishMarkdown() {
	if c.tty {
		tail, midLine := c.markdown.finish()
		fmt.Fprint(c.out, c.styles.feed(tail))
		c.styles = terminalStyleFilter{}
		if tail != "" || midLine {
			c.needsNewline = midLine
		}
	}
}

func (c *lineClient) stopThinking() {
	if c.thinking {
		fmt.Fprintln(c.activity, terminalReset)
		c.thinking = false
		c.styles = terminalStyleFilter{}
	}
}

func (c *lineClient) style(text, sgr string) string {
	if c.tty {
		return sgr + text + terminalReset
	}
	return text
}

func (c *lineClient) emit(u ada.Update) {
	if u.Depth > 0 {
		c.agentActivity(u)
		return
	}
	switch u.Kind {
	case "text":
		c.stopThinking()
		if c.tty {
			fmt.Fprint(c.out, c.styles.feed(c.markdown.feed(u.Text)))
			c.needsNewline = c.markdown.midLine
		} else if u.Text != "" {
			fmt.Fprint(c.out, u.Text)
			c.needsNewline = !strings.HasSuffix(u.Text, "\n")
		}
	case "thinking":
		if c.tty {
			if !c.thinking {
				c.finishMarkdown()
				fmt.Fprint(c.activity, "\x1b[2;3m")
				c.thinking = true
			}
			fmt.Fprint(c.activity, c.styles.feed(u.Text))
		}
	case "tool_call":
		c.endLine()
		fmt.Fprintf(c.activity, "%s %s %s\n", c.style("●", terminalAccent), c.style(u.ToolName, terminalBold), c.style(lineLabel(u.Text, 120), terminalDim))
		c.lastTool = u.ToolID
	case "tool_result":
		body, overflow := strings.SplitN(strings.Trim(ada.TaintBody(u.Text), terminalWhitespace), "\n", 4), 0
		if u.ToolID != c.lastTool {
			fmt.Fprintln(c.activity, c.style("  ⎿ ("+u.ToolName+")", terminalDim))
		}
		if len(body) == 4 {
			overflow = strings.Count(body[3], "\n") + 1
			body = body[:3]
		}
		color := terminalDim
		if u.IsError {
			color = "\x1b[31m"
		}
		for _, line := range body {
			fmt.Fprintln(c.activity, c.style("  ⎿ "+lineLabel(line, 140), color))
		}
		if overflow > 0 {
			fmt.Fprintln(c.activity, c.style(fmt.Sprintf("  ⎿ … %d more lines", overflow), terminalDim))
		}
	case "notice":
		c.endThinking()
		fmt.Fprintln(c.activity, c.style("["+plain(u.Text)+"]", "\x1b[33m"))
	case "error":
		c.endThinking()
		fmt.Fprintln(c.activity, c.style("error: "+plain(u.Text), "\x1b[31m"))
	case "turn_end":
		c.endThinking()
	}
}

func (c *lineClient) agentActivity(u ada.Update) {
	pad := strings.Repeat("  ", min(u.Depth, 4))
	switch u.Kind {
	case "agent_start":
		c.endLine()
		fmt.Fprintf(c.activity, "%s%s %s %s\n", pad, c.style("◆", "\x1b[35m"), c.style(u.Agent, terminalBold), c.style(lineLabel(u.Text, 100)+" · "+u.SessionID, terminalDim))
	case "tool_call":
		c.endLine()
		fmt.Fprintln(c.activity, pad+c.style(fmt.Sprintf("  %s: %s %s", u.Agent, u.ToolName, lineLabel(u.Text, 100)), terminalDim))
	case "agent_end":
		c.endLine()
		text := fmt.Sprintf("  %s done: %s · %s tokens · $%s", u.Agent, plain(u.Text), ada.HumanTokens(u.TokensIn+u.TokensOut), ada.FormatDecimal(u.Cost, 2))
		fmt.Fprintln(c.activity, pad+c.style(text, terminalDim))
	case "agent_status", "notice":
		fmt.Fprintln(c.activity, pad+c.style("  "+u.Agent+": "+plain(u.Text), terminalDim))
	case "error":
		fmt.Fprintln(c.activity, pad+c.style("  "+u.Agent+": error: "+plain(u.Text), "\x1b[31m"))
	}
}

func lineLabel(text string, limit int) string {
	return clipLine(plain(text), limit)
}

func clipLine(text string, limit int) string {
	text, _, _ = strings.Cut(text, "\n")
	if len(text) <= limit {
		return text
	}
	for !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
