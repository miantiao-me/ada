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
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

const lineTooLongMessage = "ada: line too long, use --prompt-file - for a longer prompt"

func lineLoop(ctx context.Context, k *ada.Kernel, id string, opt options, in *os.File, out, stderr io.Writer, resumeToken string) int {
	client := newLineClient(out, stderr)
	interactive := isTerminal(in)
	var editor *lineEditor
	// Keep the editor on a visible terminal even with diagnostics redirected.
	// Only the original stderr can enable permission prompts.
	tty, _ := stderr.(*os.File)
	if !isTerminal(tty) && client.tty {
		tty = out.(*os.File)
	}
	if interactive && isTerminal(tty) {
		editor = newLineEditor(in, tty)
		if profile := terminalProfile(tty); profile > colorprofile.NoTTY {
			editor.browse = &browser{kernel: k, profile: profile}
		}
		defer editor.close()
		if isTerminal(stderr) {
			client.activity = promptWriter{editor, tty}
		}
		if client.tty {
			client.out = promptWriter{editor, out.(*os.File)}
		}
	}
	notice := func(u ada.Update) {
		client.mu.Lock()
		defer client.mu.Unlock()
		client.beforeActivity()
		printNotice(client.activity, u)
	}
	unsubscribe := k.SubscribeNotices(notice)
	defer func() { unsubscribe() }()
	// Keep background jobs alive while another project's configuration is active.
	workspaces := map[string]*ada.Kernel{k.CWD: k}
	if opt.defaults == nil {
		opt.defaults = new(k.Config)
	}
	defaults := map[string]*ada.Config{k.CWD: opt.defaults}
	k.AttachSession(id)
	printBanner(ctx, k, id, opt.noSave, editor != nil && editor.browse != nil, stderr)
	status := 0
	approve := terminalApproval(in, stderr, editor)
	scan := bufio.NewScanner(in)
	input := loginInput{file: in, scan: scan, editor: editor}
	if editor != nil {
		input.prompts = editor.tty
	}
	// A global save can affect several open workspaces. Resolve each project's
	// overrides again when switching sessions, keeping the live provider state.
	refreshDefaults := func(cwd string) error {
		current, err := opt.config(cwd)
		if err != nil {
			return err
		}
		base := defaults[cwd]
		base.Model, base.Effort, base.Fast = current.Model, current.Effort, current.Fast
		base.PermissionMode = current.PermissionMode
		return nil
	}
	readLine := func() (inputLine, error) {
		if editor != nil {
			return editor.next(ctx)
		}
		if interactive {
			fmt.Fprint(stderr, lineMarker)
		}
		if scan.Scan() {
			return inputLine{text: scan.Text()}, nil
		}
		if interactive {
			fmt.Fprintln(stderr)
		}
		if err := scan.Err(); err != nil {
			return inputLine{}, err
		}
		return inputLine{}, io.EOF
	}
	terminal := terminalStatus(stderr)
	var resume programResume
	if interactive {
		resume = programResume{out: terminal.out, token: resumeToken}
		if resume.out != nil && resume.token != "" && !opt.noSave {
			stop := resume.watchContinue()
			defer stop()
			resume.session(opt, k.CWD, id, k.Config.PermissionMode)
		}
		terminal.report("idle")
	}
	// Only clear a resume record on a user exit. A lost terminal needs it for restore.
	quit := func() {
		resume.clear()
		terminal.report("clear")
	}
	for ctx.Err() == nil {
		line, err := readLine()
		switch {
		case errors.Is(err, readline.ErrInterrupt):
			quit()
			if command := sessionResumeCommand(opt.db, id); command != "" {
				fmt.Fprintln(stderr, "Resume with:", command)
			}
			return 130
		case errors.Is(err, io.EOF):
			if interactive && ctx.Err() == nil && term.IsTerminal(int(in.Fd())) {
				quit()
			}
			return status
		case errors.Is(err, bufio.ErrTooLong), editor == nil && len(line.text) >= bufio.MaxScanTokenSize:
			fmt.Fprintln(stderr, lineTooLongMessage)
			return 1
		case err != nil:
			fmt.Fprintln(stderr, "ada: cannot read prompt from stdin")
			return 1
		}
		prompt := line.prompt()
		if prompt == "" {
			continue
		}
		if commandPrefix(prompt) {
			command, arg := splitCommand(prompt)
			if editor != nil && line.mixedCommand(ctx, k, command, arg) {
				if maySignIn(command, arg) {
					editor.discardLoginInput(ctx)
				} else {
					editor.unsent = append(editor.unsent, line)
					editor.pauseQueue(ctx)
				}
				fmt.Fprintln(stderr, "ada: run a local command on its own line. Start a message with text before the slash.")
				continue
			}
			if command == "/exit" {
				quit()
				return status
			}
			// In raw mode Ctrl+C is a key, including during a slow local command.
			cmdCtx, output := ctx, stderr
			var cancel, finishInput func()
			if editor != nil && !maySignIn(command, arg) {
				cmdCtx, cancel = context.WithCancel(ctx)
				finishInput = editor.collect(cmdCtx, runningInput{interrupt: cancel})
				output = client.activity
			}
			previous, previousMode := id, k.Config.PermissionMode
			handled := true
			var err error
			switch command {
			case "/resume":
				ref, _ := splitCommand(arg)
				if ref == "" {
					err = errors.New("usage: /resume <session>  (run ada sessions to list IDs)")
					break
				}
				var session ada.Session
				session, err = savedSession(k.Store, k.CWD, ref)
				if err != nil {
					break
				}
				next := workspaces[session.CWD]
				if next == nil {
					next, err = opt.openWorkspace(cmdCtx, session.CWD, output)
					if err != nil {
						break
					}
					workspaces[session.CWD] = next
					defaults[session.CWD] = new(next.Config)
					defer next.Close()
				} else if id != session.ID {
					if err = refreshDefaults(session.CWD); err != nil {
						break
					}
				}
				if id != session.ID {
					nextOpt := opt
					nextOpt.defaults = defaults[session.CWD]
					if err = nextOpt.restoreSettings(next, session.ID); err != nil {
						break
					}
					opt = nextOpt
					k.DetachSession(id)
					unsubscribe()
					k, id = next, session.ID
					unsubscribe = k.SubscribeNotices(notice)
					k.AttachSession(id)
				}
				k.ResumeModel(cmdCtx, id, &k.Config)
				k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
				printResumed(output, session, k)
			case "/new":
				if err = refreshDefaults(k.CWD); err != nil {
					break
				}
				k.DetachSession(id)
				id = ""
				k.Config = *opt.defaults
				k.SetLivePermissionMode(k.Config.PermissionMode)
				k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
				fmt.Fprintln(output, "new session")
			default:
				handled, err = input.lineCommand(cmdCtx, k, &id, command, arg, opt.noSave, output)
				if previous != id {
					k.DetachSession(previous)
					k.AttachSession(id)
				}
				if !handled && !kernelCommand(command, k.AvailableCommands(cmdCtx)) {
					err = fmt.Errorf("unknown command %s (/help lists them)", plain(command))
				}
			}
			if finishInput != nil {
				finishInput()
				if cmdCtx.Err() != nil {
					err = cmdCtx.Err()
				}
				cancel()
			}
			if editor != nil && err != nil {
				switch command {
				case "/login", "/provider":
					if maySignIn(command, arg) {
						editor.discardLoginInput(ctx)
					}
				case "/resume", "/new", "/fork", "/clone", "/rewind", "/model", "/mode", "/effort", "/fast":
					// A follow-up must not silently run against the previous session,
					// permissions or model when a requested change failed.
					editor.pauseQueue(ctx)
				}
			}
			if editor != nil && (previous != id || err == nil && (command == "/new" || command == "/rewind")) {
				editor.draft.cut, editor.unsent, editor.savedDraft = nil, nil, nil
				if editor.browse != nil {
					editor.browse.kernel = k
					editor.browse.history, editor.browse.reply = nil, ""
				}
			}
			if previous != id || previousMode != k.Config.PermissionMode {
				resume.session(opt, k.CWD, id, k.Config.PermissionMode)
			}
			if err != nil {
				terminal.finish(ada.Result{}, err)
				if errors.Is(err, context.Canceled) {
					fmt.Fprintln(stderr, "\x1b[33m[cancelled]\x1b[0m")
				} else {
					fmt.Fprintln(stderr, ada.Redact(err.Error()))
				}
				if !interactive {
					return 1
				}
				continue
			}
			if handled {
				terminal.report("idle")
				continue
			}
		}
		p := ada.Prompt{Text: prompt, Approve: approve}
		if len(line.images) != 0 {
			cfg, _, err := k.EffectiveConfig(ctx, k.CWD, k.Config)
			if err == nil {
				p.Blocks, err = cfg.PastedImages(k.CWD, line.images)
			}
			if err != nil {
				fmt.Fprintln(stderr, "ada:", ada.Redact(err.Error()))
				editor.unsent = append(editor.unsent, line)
				editor.pauseQueue(ctx)
				continue
			}
			p.Text = strings.Trim(strings.ReplaceAll(line.text, "\x00", " "), terminalWhitespace)
		}
		terminal.report("working")
		if id == "" {
			var err error
			id, err = newPromptSession(ctx, k, p)
			if err != nil {
				if !interactive {
					status = 1
				}
				fmt.Fprintln(stderr, "ada:", ada.Redact(err.Error()))
				if editor != nil {
					if len(line.images) == 0 && editor.browse != nil && editor.browse.remember(prompt) {
						fmt.Fprintln(stderr, "Ctrl+G to choose a model · Ctrl+R to recall your unsent prompt")
					} else {
						editor.unsent = append(editor.unsent, line)
					}
					editor.pauseQueue(ctx)
				}
				terminal.finish(ada.Result{}, err)
				continue
			}
			resume.session(opt, k.CWD, id, k.Config.PermissionMode)
		}
		if err := client.turn(ctx, k, id, p, in, editor); err != nil && !interactive {
			status = 1
		}
		if dst, ok := out.(*commandOutput); ok && dst.err != nil {
			return status // Finish the current turn, then let Run report the write failure.
		}
	}
	return 130
}

func (opt options) openWorkspace(ctx context.Context, cwd string, stderr io.Writer) (*ada.Kernel, error) {
	cfg, err := opt.config(cwd)
	if err != nil {
		return nil, err
	}
	k, err := ada.OpenWithOptions(cwd, opt.db, cfg, promptOptions(ctx))
	if err != nil {
		return nil, err
	}
	if cfg.ProjectExtensionsSkipped(cwd) {
		fmt.Fprintln(stderr, "Project extensions skipped. Review .ada/ and run ada trust to enable them.")
	}
	k.PluginPaths, k.DisablePlugins = opt.plugins, opt.noPlugins
	unsubscribe := startPlugins(ctx, k, stderr)
	unsubscribe()
	k.RefreshCatalogInBackground(nil)
	return k, nil
}

func printResumed(out io.Writer, session ada.Session, k *ada.Kernel) {
	fmt.Fprintf(out, "resumed %s · %d events · %s · %s · %s\n",
		session.ID, session.Events, lineLabel(session.Title, 60), k.Config.Model, plain(k.CWD))
}

func printBanner(ctx context.Context, k *ada.Kernel, id string, ephemeral, shortcuts bool, stderr io.Writer) {
	cfg, _, err := k.EffectiveConfig(ctx, k.CWD, k.Config)
	if err == nil {
		err = cfg.CheckModelAccess()
	}
	sandbox := "off"
	if cfg.Sandbox != "off" {
		sandbox = ada.SandboxDescription()
	}
	badge := ""
	if ephemeral {
		badge = " · ephemeral"
	}
	fmt.Fprintf(stderr, "\x1b[1;36m●\x1b[0m \x1b[1mada\x1b[0m %s  \x1b[2m%s · %s · sandbox: %s%s\x1b[0m\n",
		ada.Version, cfg.Model, cfg.PermissionMode, sandbox, badge)
	if err != nil {
		fmt.Fprintln(stderr, "Not ready:", plain(ada.Redact(err.Error())))
		if shortcuts {
			fmt.Fprintln(stderr, "Ctrl+G to choose a model · /login codex or /login grok to sign in · /provider to check access")
		}
	} else {
		fmt.Fprintln(stderr, "Model configured")
	}
	if id != "" {
		if session, err := k.Store.Session(id); err == nil {
			printResumed(stderr, session, k)
		}
	}
	help := "/help for commands"
	if shortcuts {
		help += " · Ctrl+P search · Ctrl+C clear or cancel · Ctrl+D exit"
		fmt.Fprintln(stderr, terminalDim+"While working, Enter guides the next call · Ctrl+Enter or Ctrl+J queues a turn"+terminalReset)
	}
	fmt.Fprintln(stderr, terminalDim+help+terminalReset)
	fmt.Fprintln(stderr)
}

// Local actions must never silently consume the rest of a draft. Agent
// commands can take multiline arguments and attachments. Compaction accepts
// text only, and /exit must be explicit even in a single-line draft.
func (line inputLine) mixedCommand(ctx context.Context, k *ada.Kernel, command, arg string) bool {
	switch command {
	case "/exit":
		return arg != "" || strings.Contains(line.text, "\n")
	case "/compact":
		return len(line.images) != 0
	}
	if len(line.images) == 0 && !strings.Contains(line.text, "\n") {
		return false
	}
	return !kernelCommand(command, k.AvailableCommands(ctx))
}

func kernelCommand(command string, commands []ada.Command) bool {
	name := strings.TrimPrefix(command, "/")
	if name == "compact" || strings.HasPrefix(name, "mcp__") {
		return true
	}
	for _, available := range commands {
		if available.Name == name {
			return available.Source != "built-in"
		}
	}
	return false
}

func (in loginInput) lineCommand(ctx context.Context, k *ada.Kernel, id *string, command, arg string, ephemeral bool, out io.Writer) (bool, error) {
	first, scope := splitCommand(arg)
	switch command {
	case "/help":
		fmt.Fprintln(out, replHelp(k.AvailableCommands(ctx)))
	case "/status":
		cfg, tools, err := k.EffectiveConfig(ctx, k.CWD, k.Config)
		if err != nil {
			return true, err
		}
		cfg = lineModelConfig(cfg)
		meta := ada.ModelDetails(cfg, cfg.Model)
		fmt.Fprintln(out, settingsStatus(cfg, meta, k.CWD, *id, ephemeral))
		if cfg.Task.Profile != "" {
			fmt.Fprintln(out, "profile  ", plain(cfg.Task.Profile))
			if tools != nil {
				available := strings.Join(tools, ", ")
				if available == "" {
					available = "none"
				}
				fmt.Fprintln(out, "tools    ", plain(available))
			}
		}
	case "/mode", "/model", "/effort", "/fast":
		if scope != "" && scope != "--global" && scope != "--project" {
			return true, errors.New("usage: " + command + " <value> [--project|--global]")
		}
		return true, in.lineSetting(ctx, k, strings.TrimPrefix(command, "/"), first, scope, out)
	case "/provider":
		if scope != "" {
			return true, errors.New("usage: /provider [name]")
		}
		return true, in.lineProvider(ctx, k, k.Config, first, out)
	case "/login":
		if scope != "" {
			return true, errors.New(replLoginUsage)
		}
		return true, in.lineSignIn(ctx, k, k.Config, first, out)
	case "/logout", "/usage":
		if scope != "" {
			return true, errors.New("usage: " + command + " [provider]")
		}
		return true, replSubscription(ctx, k.Config, strings.TrimPrefix(command, "/"), first, out)
	default:
		handled, err := sessionCommand(ctx, k, id, command, arg, out)
		if (command == "/fork" || command == "/clone") && err == nil {
			k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
		}
		return handled, err
	}
	return true, nil
}

func (in loginInput) lineSetting(ctx context.Context, k *ada.Kernel, key, value, scope string, out io.Writer) error {
	var confirmation string
	switch key {
	case "mode":
		cfg, _, err := k.EffectiveConfig(ctx, k.CWD, k.Config)
		if err != nil {
			return err
		}
		if value == "" {
			fmt.Fprintln(out, "permission mode: "+cfg.PermissionMode)
			return nil
		}
		mode := ada.ParsePermissionMode(value)
		if mode == "" {
			return errors.New(modeUsage)
		}
		if cfg.PermissionMode == "read-only" && mode != "read-only" {
			return errors.New("this session is read-only")
		}
		k.Config.PermissionMode = mode
		k.SetLivePermissionMode(mode)
		key, value = "permission_mode", mode
		confirmation = "permission mode → " + mode
	case "model":
		if value == "" {
			cfg := lineModelConfig(k.Config)
			meta := ada.ModelDetails(cfg, cfg.Model)
			fmt.Fprintf(out, "%s · %s · %s · context %d · max out %d%s\n",
				cfg.Model, meta.API, meta.BaseURL, meta.Context, meta.MaxOutput, reasoningLabel(meta))
			return nil
		}
		meta, err := k.Config.SetModel(ctx, value)
		if err != nil {
			return err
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
			return nil
		}
		if !ada.ValidEffort(value) {
			return errors.New(effortUsage)
		}
		k.Config.Effort = value
		confirmation = effortConfirmation(k.Config.Model, meta, value)
	case "fast":
		if value != "" && value != "on" && value != "off" {
			return errors.New(fastUsage)
		}
		on := value == "on" || value == "" && !k.Config.FastMode()
		k.Config.Fast = new(on)
		value = "off"
		if on {
			value = "on"
		}
		confirmation = fastConfirmation(k.Config.Model, ada.ModelDetails(k.Config.WithModelCatalog(), k.Config.Model), on)
	}
	k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
	if scope == "" {
		fmt.Fprintln(out, confirmation+" · this session")
		return nil
	}
	cwd := ""
	if scope == "--project" {
		cwd = k.CWD
	}
	path, err := ada.SaveSettingPath(cwd, key, value)
	if err != nil {
		message := "cannot write the config file"
		if errors.Is(err, ada.ErrSettingNotObject) {
			message = "the config file is not a JSON object"
		}
		return errors.New(confirmation + " · this session only · " + message)
	}
	fmt.Fprintln(out, confirmation+" · saved to "+homePath(path))
	return nil
}

func lineModelConfig(cfg ada.Config) ada.Config {
	cfg = cfg.WithModelCatalog()
	if ref, ok := ada.ResolveModel(cfg, cfg.Model); ok {
		cfg.Model = ref
	}
	return cfg
}

func (in loginInput) lineSignIn(ctx context.Context, k *ada.Kernel, cfg ada.Config, arg string, out io.Writer) error {
	provider := replLoginProvider(cfg.Model, arg)
	if arg == "" {
		arg, _ = ada.SplitModel(cfg.Model)
	}
	if cfg.ExternalProvider(arg) {
		provider = arg
	}
	if provider == "" {
		return errors.New(replLoginUsage)
	}
	// The editor releases the terminal for sign-in. Keep Ctrl+C scoped to
	// this command while waiting for the browser, provider and model list.
	if isTerminal(in.file) {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt)
		defer stop()
	}
	if in.editor != nil {
		in.editor.discardLoginInput(ctx)
		in.editor.close()
	}
	terminalStatus(out).blocked("auth")
	if cfg.ExternalProvider(provider) || ada.IsGatewayLogin(provider) {
		if err := signInError(provider, in.gateway(ctx, cfg, provider, out)); err != nil {
			return err
		}
		return in.chooseModel(ctx, k, provider, out)
	}
	finish := k.BeginNotificationWork()
	defer finish()
	notice := func(message string) { printNotice(out, ada.Update{Text: message}) }
	if err := signInError(provider, ada.SignInInteractive(ctx, cfg, provider, out, notice)); err != nil {
		return err
	}
	return in.chooseModel(ctx, k, provider, out)
}

func (in loginInput) lineProvider(ctx context.Context, k *ada.Kernel, cfg ada.Config, id string, out io.Writer) error {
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
		return nil
	}
	p, message := providerSelection(cfg, id)
	if message != "" {
		if p.ID == "" || p.CredentialError != nil {
			return errors.New(message)
		}
		fmt.Fprintln(out, message)
	} else if ada.SubscriptionID(p.ID) != "" {
		return in.lineSignIn(ctx, k, cfg, p.ID, out)
	} else {
		fmt.Fprintf(out, "run `ada secret set %s` to store its API key (reads stdin)\n", p.ID)
	}
	return nil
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
	mu                   sync.Mutex
	out, activity        io.Writer
	tty                  bool
	interactiveQuestions bool
	needsNewline         bool
	thinking             bool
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
	fmt.Fprintln(c.activity, c.style("[next model call]", terminalDim), lineLabel(text, 120))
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
			input.steer = func(text string) error { return c.steer(k, id, text) }
			p.OnSteer = c.showGuidance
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
	c.finishMarkdown()
	c.stopThinking()
	if c.needsNewline {
		fmt.Fprintln(c.out)
		c.needsNewline = false
	}
}

// Redirected replies must stay continuous when stderr receives a notice.
func (c *lineClient) beforeActivity() {
	if c.tty {
		c.endLine()
	}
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
				c.endLine()
				fmt.Fprint(c.activity, "\x1b[2;3m")
				c.thinking = true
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
	pad := strings.Repeat("  ", min(u.Depth, 4))
	switch u.Kind {
	case "agent_start":
		c.beforeActivity()
		fmt.Fprintf(c.activity, "%s%s %s %s\n", pad, c.style("◆", "\x1b[35m"), c.style(u.Agent, terminalBold), c.style(lineLabel(u.Text, 100)+" · "+u.SessionID, terminalDim))
	case "tool_call":
		c.beforeActivity()
		fmt.Fprintln(c.activity, pad+c.style(fmt.Sprintf("  %s: %s %s", u.Agent, lineLabel(u.ToolName, 100), lineLabel(u.Text, 100)), terminalDim))
	case "agent_end":
		c.beforeActivity()
		text := fmt.Sprintf("  %s done: %s · %s tokens · $%s", u.Agent, plain(u.Text), ada.HumanTokens(u.TokensIn+u.TokensOut), ada.FormatDecimal(u.Cost, 2))
		fmt.Fprintln(c.activity, pad+c.style(text, terminalDim))
	case "agent_status", "notice":
		c.beforeActivity()
		fmt.Fprintln(c.activity, pad+c.style("  "+u.Agent+": "+plain(u.Text), terminalDim))
	case "error":
		c.beforeActivity()
		fmt.Fprintln(c.activity, pad+c.style("  "+u.Agent+": error: "+plain(u.Text), "\x1b[31m"))
	}
}

func lineLabel(text string, limit int) string {
	text, _, _ = strings.Cut(plain(text), "\n")
	return ansi.Truncate(text, limit, "")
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
		return true, printTree(k.Store, k.CWD, *id, out)
	case "/rewind":
		if *id == "" {
			return true, errors.New("usage: /rewind <event-id> [--no-files] [--force]")
		}
		args := strings.FieldsFunc(arg, func(r rune) bool { return strings.ContainsRune(terminalWhitespace, r) })
		var opt options
		cmd := opt.rewindCommand()
		if err := cmd.ParseFlags(args); err != nil {
			return true, err
		}
		if cmd.ValidateArgs(cmd.Flags().Args()) != nil {
			return true, errors.New("usage: /rewind <event-id> [--no-files] [--force]")
		}
		target := cmd.Flags().Arg(0)
		event, err := k.Store.ResolveEvent(target)
		if errors.Is(err, ada.ErrNotFound) || err == nil && event.Session != *id {
			return true, fmt.Errorf("no event %s in this session", target)
		}
		if err != nil {
			return true, err
		}
		result, err := k.Rewind(*id, event.ID, !opt.noFiles, opt.force)
		if err != nil {
			return true, err
		}
		fmt.Fprintf(out, "head → %s (%s). The next message starts a new branch.\n", ada.ShortID(event.ID), event.Kind)
		if summary := result.Summary(k.CWD); summary != "" {
			fmt.Fprintln(out, summary)
		}
		if hint := result.RetryHint("/rewind"); hint != "" {
			fmt.Fprintln(out, hint)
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
			padding := strings.Repeat(" ", max(0, 28-ansi.StringWidth(label)))
			fmt.Fprintf(&b, "  %s%s%s%s %s\n", terminalAccent, label, padding, terminalReset, description)
		}
	}
	b.WriteString(terminalDim + "@path attaches a file, @path:10-20 attaches a range\n" +
		"Paste into one draft · Shift+Enter inserts a line · ↑↓ move between lines\n" +
		"Paste a local image path to attach it · Backspace removes [Image]\n" +
		"While Ada works, Enter guides the next model call · Images queue a new turn\n" +
		"Ctrl+Enter or Ctrl+J queues a new turn\n" +
		"Ctrl+P commands · Ctrl+G models · Ctrl+N sessions · Ctrl+R history · Ctrl+O last reply\n" +
		"Run local commands on a line of their own\n" +
		"In a list, Enter fills the prompt · Press Enter again to submit\n" +
		"Ctrl+C clears a draft, exits an empty prompt or cancels a turn · Ctrl+D exits\n" + websiteURL + terminalReset)
	return b.String()
}
