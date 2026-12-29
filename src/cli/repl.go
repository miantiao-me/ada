package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

func lineLoop(ctx context.Context, k *ada.Kernel, id string, ephemeral bool, in *os.File, out, stderr io.Writer) int {
	client := newLineClient(out, stderr)
	client.question = cliQuestion(in, stderr)
	unsubscribe := k.SubscribeNotices(func(u ada.Update) {
		client.mu.Lock()
		defer client.mu.Unlock()
		printNotice(stderr, u)
	})
	defer unsubscribe()
	k.AttachSession(id)
	printBanner(k, id, ephemeral, stderr)
	approve := cliApproval(in, stderr)
	scan := bufio.NewScanner(in)
	input := loginInput{in, scan}
	for ctx.Err() == nil {
		fmt.Fprint(stderr, "\x1b[1;32m› \x1b[0m")
		if !scan.Scan() {
			fmt.Fprintln(stderr)
			if err := scan.Err(); errors.Is(err, bufio.ErrTooLong) {
				fmt.Fprintln(stderr, "ada: line too long, use --prompt-file - for a longer prompt")
			} else if err != nil {
				fmt.Fprintln(stderr, "ada: cannot read prompt from stdin")
				return 1
			}
			return 0
		}
		prompt := strings.Trim(scan.Text(), terminalWhitespace)
		if prompt == "" {
			continue
		}
		if strings.HasPrefix(prompt, "/") {
			command, arg := splitCommand(prompt)
			switch command {
			case "/exit", "/quit":
				return 0
			case "/new", "/clear":
				k.DetachSession(id)
				id = ""
				fmt.Fprintln(stderr, "new session")
				continue
			}
			previous := id
			if input.lineCommand(ctx, k, &id, command, arg, ephemeral, stderr) {
				if previous != id {
					k.DetachSession(previous)
					k.AttachSession(id)
				}
				continue
			}
			if !kernelCommand(command, k.AvailableCommands(ctx)) {
				fmt.Fprintf(stderr, "unknown command %s (/help lists them)\n", plain(command))
				continue
			}
		}
		if id == "" {
			session, err := k.NewSession("")
			if err != nil {
				fmt.Fprintln(stderr, "ada:", ada.Redact(err.Error()))
				continue
			}
			id = session.ID
		}
		client.turn(ctx, k, id, prompt, approve)
	}
	return 130
}

func printBanner(k *ada.Kernel, id string, ephemeral bool, stderr io.Writer) {
	sandbox := "off"
	if k.Config.Sandbox != "off" {
		sandbox = ada.SandboxDescription()
	}
	badge := ""
	if ephemeral {
		badge = " · ephemeral"
	}
	fmt.Fprintf(stderr, "\x1b[1;36m●\x1b[0m \x1b[1mada\x1b[0m %s  \x1b[2m%s · %s · sandbox: %s%s\x1b[0m\n",
		ada.Version, k.Config.Model, k.Config.PermissionMode, sandbox, badge)
	if id != "" {
		if session, err := k.Store.Session(id); err == nil {
			fmt.Fprintf(stderr, "  \x1b[2mresumed %s · %d events · %s\x1b[0m\n", session.ID, session.Events, lineLabel(session.Title, 60))
		}
	}
	fmt.Fprint(stderr, "\x1b[2m/help for commands · Ctrl-C cancels a turn · Ctrl-D exits\x1b[0m\n\n")
}

func kernelCommand(command string, commands []ada.Command) bool {
	name := strings.TrimPrefix(command, "/")
	if name == "compact" || strings.HasPrefix(name, "mcp__") {
		return true
	}
	for _, available := range commands {
		if available.Name == name || slices.Contains(available.Aliases, name) {
			return available.Source != "built-in"
		}
	}
	return false
}

func (in loginInput) lineCommand(ctx context.Context, k *ada.Kernel, id *string, command, arg string, ephemeral bool, out io.Writer) bool {
	first, _ := splitCommand(arg)
	switch command {
	case "/help":
		fmt.Fprintln(out, replHelp(k.AvailableCommands(ctx)))
	case "/status", "/session":
		cfg := lineModelConfig(k.Config)
		meta := ada.ModelDetails(cfg, cfg.Model)
		fmt.Fprintln(out, settingsStatus(cfg, meta, k.CWD, *id, ephemeral))
	case "/mode":
		if first == "" {
			fmt.Fprintln(out, "permission mode: "+k.Config.PermissionMode)
		} else if mode := ada.ParsePermissionMode(first); mode != "" {
			k.Config.PermissionMode = mode
			k.SetLivePermissionMode(mode)
			fmt.Fprintln(out, "permission mode → "+mode)
		} else {
			fmt.Fprintln(out, modeUsage)
		}
	case "/model", "/effort", "/fast":
		lineSetting(ctx, k, strings.TrimPrefix(command, "/"), first, out)
	case "/provider":
		in.lineProvider(ctx, k, k.Config, arg, out)
	case "/login":
		in.lineSignIn(ctx, k, k.Config, first, out)
	case "/logout", "/usage":
		if err := replSubscription(ctx, k.Config, strings.TrimPrefix(command, "/"), first, out); err != nil {
			fmt.Fprintln(out, ada.Redact(err.Error()))
		}
	default:
		handled, err := sessionCommand(ctx, k, id, command, arg, out)
		if err != nil {
			fmt.Fprintln(out, ada.Redact(err.Error()))
		}
		if (command == "/resume" || command == "/fork" || command == "/clone") && err == nil {
			k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
		}
		return handled
	}
	return true
}

func lineSetting(ctx context.Context, k *ada.Kernel, key, value string, out io.Writer) {
	var confirmation string
	switch key {
	case "model":
		if value == "" {
			cfg := lineModelConfig(k.Config)
			meta := ada.ModelDetails(cfg, cfg.Model)
			fmt.Fprintf(out, "%s · %s · %s · context %d · max out %d%s\n",
				cfg.Model, meta.API, meta.BaseURL, meta.Context, meta.MaxOutput, reasoningLabel(meta))
			return
		}
		meta, err := k.Config.SetModel(ctx, value)
		if err != nil {
			fmt.Fprintln(out, plain(ada.Redact(err.Error())))
			return
		}
		value = k.Config.Model
		confirmation = modelConfirmation(value, meta)
	case "effort":
		meta := ada.ModelDetails(k.Config.WithModelCatalog(), k.Config.Model)
		if value == "" {
			effort := meta.ReasoningEffort(k.Config.Effort)
			if effort == "" {
				effort = "(this model does not reason)"
			}
			fmt.Fprintln(out, "effort: "+effort)
			return
		}
		if !ada.ValidEffort(value) {
			fmt.Fprintln(out, effortUsage)
			return
		}
		k.Config.Effort = value
		confirmation = effortConfirmation(k.Config.Model, meta, value)
	case "fast":
		if value != "" && value != "on" && value != "off" {
			fmt.Fprintln(out, fastUsage)
			return
		}
		on := value == "on" || value == "" && !k.Config.FastMode()
		k.Config.Fast = on
		value = "off"
		if on {
			value = "on"
		}
		confirmation = fastConfirmation(k.Config.Model, ada.ModelDetails(k.Config.WithModelCatalog(), k.Config.Model), on)
	}
	k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
	fmt.Fprintln(out, confirmation+saveSetting(k.CWD, key, value))
}

func lineModelConfig(cfg ada.Config) ada.Config {
	cfg = cfg.WithModelCatalog()
	if ref, ok := ada.ResolveModel(cfg, cfg.Model); ok {
		cfg.Model = ref
	}
	return cfg
}

func (in loginInput) lineSignIn(ctx context.Context, k *ada.Kernel, cfg ada.Config, arg string, out io.Writer) {
	provider := replLoginProvider(cfg.Model, arg)
	if arg == "" {
		arg, _ = ada.SplitModel(cfg.Model)
	}
	if cfg.ExternalProvider(arg) {
		provider = arg
	}
	if provider == "" {
		fmt.Fprintln(out, replLoginUsage)
		return
	}
	if cfg.ExternalProvider(provider) || ada.IsGatewayLogin(provider) {
		if err := signInError(provider, in.gateway(ctx, cfg, provider, out)); err != nil {
			fmt.Fprintln(out, err)
		}
		return
	}
	finish := k.BeginNotificationWork()
	defer finish()
	notice := func(message string) { printNotice(out, ada.Update{Text: message}) }
	if err := signInError(provider, ada.SignInInteractive(ctx, cfg, provider, out, notice)); err != nil {
		notice(err.Error())
	}
}

func (in loginInput) lineProvider(ctx context.Context, k *ada.Kernel, cfg ada.Config, id string, out io.Writer) {
	if id == "" {
		current, _ := ada.SplitModel(cfg.Model)
		p, _ := ada.ProviderStatus(cfg, current)
		if p.Connected {
			fmt.Fprintf(out, "provider: %s · connected via %s\n", current, p.Credential)
		} else if p.CredentialError != nil {
			fmt.Fprintf(out, "provider: %s · %s\n", current, p.Credential)
		} else {
			fmt.Fprintf(out, "provider: %s · not connected\n", current)
		}
		fmt.Fprintln(out, "use /provider <name> to check another provider")
		return
	}
	p, message := providerSelection(cfg, id)
	if message != "" {
		fmt.Fprintln(out, message)
	} else if ada.SubscriptionID(p.ID) != "" {
		in.lineSignIn(ctx, k, cfg, p.ID, out)
	} else {
		fmt.Fprintf(out, "run `ada secret set %s` to store its API key (reads stdin)\n", p.ID)
	}
}

func providerSelection(cfg ada.Config, arg string) (ada.ProviderInfo, string) {
	id, _ := splitCommand(arg)
	p, ok := ada.ProviderSelectionStatus(cfg, id)
	if !ok {
		return ada.ProviderInfo{}, fmt.Sprintf("unknown provider %s (`ada models --refresh` updates the catalog)", plain(id))
	}
	env, expectsEnv := strings.CutPrefix(p.Credential, "config expects $")
	switch {
	case p.Connected:
		return p, fmt.Sprintf("%s is connected via %s", p.Name, p.Credential)
	case p.CredentialError != nil:
		return p, plain(ada.Redact(p.CredentialError.Error()))
	case cfg.ExternalProvider(p.ID):
		return p, fmt.Sprintf("run `ada login %s` to sign in", p.ID)
	case p.ID == "router" && p.Credential == "model_routes.allowed":
		return p, "configure model_routes.allowed to use a router"
	case expectsEnv:
		return p, fmt.Sprintf("%s: your config reads the key from $%s; set it and restart ada", p.Name, env)
	}
	return p, ""
}

type lineClient struct {
	question      ada.QuestionHandler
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

func (c *lineClient) turn(ctx context.Context, k *ada.Kernel, id, prompt string, approve ada.Approve) {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	finished := false
	started := time.Now()
	unsubscribe := k.Subscribe(func(update ada.Update) {
		if update.SessionID == "" {
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if !finished && !update.BeforeTurnStart {
			c.emit(update)
		} else if update.Kind == "notice" {
			printNotice(c.activity, update)
		}
	})
	defer unsubscribe()
	result, err := terminalPrompt(ctx, k, id, ada.Prompt{Text: prompt, Approve: approve, Question: c.question})
	c.mu.Lock()
	defer c.mu.Unlock()
	finished = true
	c.endLine()
	if err != nil {
		fmt.Fprintf(c.activity, "\x1b[31merror: %s\x1b[0m\n", ada.Redact(err.Error()))
	}
	if result.Stop == "cancelled" || errors.Is(err, context.Canceled) {
		fmt.Fprintln(c.activity, "\x1b[33m[cancelled]\x1b[0m")
	}
	model := lineModelConfig(k.Config).Model
	fmt.Fprintf(c.activity, "\x1b[2m%s\x1b[0m\n\n", turnSummary(model, result, time.Since(started)))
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
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func sessionCommand(ctx context.Context, k *ada.Kernel, id *string, command, arg string, out io.Writer) (bool, error) {
	switch command {
	case "/agents":
		if target, stop := strings.CutPrefix(arg, "stop"); stop {
			count := k.StopAgents(*id, strings.Trim(target, terminalWhitespace))
			word := "sub-agents"
			if count == 1 {
				word = "sub-agent"
			}
			fmt.Fprintf(out, "stopping %d %s\n", count, word)
			return true, nil
		}
		return true, k.DescribeTerminalSession(ctx, *id, "agents", out)
	case "/skills":
		return true, k.DescribeTerminalSession(ctx, *id, "skills", out)
	case "/tools", "/plugins":
		return true, k.DescribeSession(ctx, *id, strings.TrimPrefix(command, "/"), out)
	case "/shells":
		return true, k.ShellStatus("", arg, out)
	case "/reload":
		return true, k.ReloadPlugins(ctx, *id, out)
	case "/resume":
		ref, _ := splitCommand(arg)
		if ref == "" {
			fmt.Fprintln(out, "usage: /resume <session>  (run ada sessions to list IDs)")
			return true, nil
		}
		session, err := k.Store.Session(ref)
		if errors.Is(err, ada.ErrNotFound) {
			return true, fmt.Errorf("no session %s", plain(ref))
		}
		if err != nil {
			return true, err
		}
		*id = session.ID
		k.ResumeModel(ctx, session.ID, &k.Config)
		fmt.Fprintf(out, "resumed %s · %d events · %s · %s\n", session.ID, session.Events, lineLabel(session.Title, 60), k.Config.Model)
	case "/fork", "/clone":
		if *id == "" {
			return true, errors.New("no session yet")
		}
		ref, rest := splitCommand(arg)
		if ref == "--summary" {
			ref, rest = "", "--summary"
		}
		if rest != "" && rest != "--summary" {
			return true, errors.New("usage: /fork [event] [--summary] or /clone")
		}
		next, err := k.Branch(ctx, *id, ref, command == "/clone", rest == "--summary")
		if err != nil {
			return true, err
		}
		*id = next.ID
		k.ResumeModel(ctx, next.ID, &k.Config)
		fmt.Fprintln(out, "switched to", next.ID)
		return true, nil
	case "/tree":
		if *id == "" {
			return true, errors.New("no session yet")
		}
		return true, printTree(k.Store, *id, out)
	case "/rewind":
		if *id == "" {
			return true, errors.New("usage: /rewind <event-id> [--no-files] [--force]")
		}
		args := strings.FieldsFunc(arg, func(r rune) bool { return strings.ContainsRune(terminalWhitespace, r) })
		target, files, force := rewindOptions(args)
		if target == "" {
			fmt.Fprintln(out, "usage: /rewind <event-id> [--no-files] [--force]")
			return true, nil
		}
		event, err := k.Store.ResolveEvent(target)
		if errors.Is(err, ada.ErrNotFound) || err == nil && event.Session != *id {
			return true, fmt.Errorf("no event %s in this session", target)
		}
		if err != nil {
			return true, err
		}
		result, err := k.Rewind(*id, event.ID, files, force)
		if err != nil {
			return true, err
		}
		fmt.Fprintf(out, "head → %s (%s). The next message starts a new branch.\n", ada.ShortID(event.ID), event.Kind)
		if summary := result.Summary(k.CWD); summary != "" {
			fmt.Fprintln(out, summary)
		}
	default:
		return false, nil
	}
	return true, nil
}

const (
	modeUsage   = "usage: /mode ask|auto|yolo|read-only"
	effortUsage = "usage: /effort none|minimal|low|medium|high|xhigh|max"
	fastUsage   = "usage: /fast [on|off]"
)

func homePath(path string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if path == home {
			return "~"
		}
		if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
			return "~" + string(filepath.Separator) + rest
		}
	}
	return path
}

func saveSetting(cwd, key string, value any) string {
	path, err := ada.SaveSettingPath(cwd, key, value)
	if err != nil {
		if errors.Is(err, ada.ErrSettingNotObject) {
			return " · not saved: the config file is not a JSON object"
		}
		return " · not saved: cannot write the config file"
	}
	return " · saved to " + homePath(path)
}

func splitCommand(line string) (string, string) {
	if i := strings.IndexAny(line, terminalWhitespace); i >= 0 {
		return line[:i], strings.Trim(line[i:], terminalWhitespace)
	}
	return line, ""
}

func reasoningLabel(meta ada.ModelSpec) string {
	if meta.Reasoning {
		return " · reasoning"
	}
	return ""
}

func modelConfirmation(model string, meta ada.ModelSpec) string {
	return fmt.Sprintf("model → %s (%s)", model, meta.API)
}

func effortConfirmation(model string, meta ada.ModelSpec, want string) string {
	switch effective := meta.ReasoningEffort(want); effective {
	case "":
		return fmt.Sprintf("effort → %s (%s does not reason; applies when you switch models)", want, model)
	case want:
		return "effort → " + want
	default:
		return fmt.Sprintf("effort → %s (%s accepts %s)", want, model, effective)
	}
}

func fastConfirmation(model string, meta ada.ModelSpec, on bool) string {
	if !on {
		return "fast mode off"
	}
	if meta.Fast.Tier == "" {
		return fmt.Sprintf("fast mode on (%s has none; applies to models that do)", model)
	}
	return "fast mode on: faster output at premium pricing"
}

func settingsStatus(cfg ada.Config, meta ada.ModelSpec, cwd, id string, ephemeral bool) string {
	if id == "" {
		id = "(new; created by the first message)"
	}
	if ephemeral {
		id += " (ephemeral)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "session   %s\nmodel     %s · %s · context %s · max out %s%s\n",
		id, cfg.Model, meta.API, ada.HumanTokens(meta.Context), ada.HumanTokens(meta.MaxOutput), reasoningLabel(meta))
	if effort := meta.ReasoningEffort(cfg.Effort); effort != "" {
		fmt.Fprintln(&b, "effort    "+effort)
	}
	if cfg.FastMode() {
		fast := "on"
		if meta.Fast.Tier == "" {
			fast += " (this model has no fast mode)"
		}
		fmt.Fprintln(&b, "fast      "+fast)
	}
	sandbox := "off"
	if cfg.Sandbox != "off" {
		sandbox = ada.SandboxDescription()
	}
	if !cfg.Network {
		sandbox += " · no network"
	}
	fmt.Fprintf(&b, "mode      %s\nsandbox   %s\ncwd       %s", cfg.PermissionMode, sandbox, cwd)
	return b.String()
}

func replHelp(commands []ada.Command) string {
	var b strings.Builder
	for _, group := range []string{"commands", "agent commands"} {
		fmt.Fprintln(&b, terminalBold+group+terminalReset)
		for _, cmd := range commands {
			if (cmd.Source == "built-in") != (group == "commands") {
				continue
			}
			if strings.HasPrefix(cmd.Source, "mcp:") {
				continue
			}
			label := "/" + plain(cmd.Name) + " " + plain(cmd.ArgumentHint)
			description := plain(cmd.Description)
			switch {
			case filepath.Base(cmd.Source) == "SKILL.md":
				description = "skill: " + lineLabel(description, 90)
			case cmd.Source != "built-in" && cmd.Source != "builtin":
				description = lineLabel(description, 100)
			}
			padding := strings.Repeat(" ", max(0, 28-len(label)))
			fmt.Fprintf(&b, "  %s%s%s%s %s\n", terminalAccent, label, padding, terminalReset, description)
		}
	}
	b.WriteString(terminalDim + "@path attaches a file, @path:10-20 attaches a range\nCtrl+C cancels a turn · Ctrl+D exits" + terminalReset)
	return b.String()
}
