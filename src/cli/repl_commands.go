package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/x/ansi"
	ada "github.com/miantiao-me/ada/src"
)

// Local actions must never silently consume the rest of a draft. Agent
// commands can take multiline arguments and attachments. Compaction accepts
// text only, and /exit must be explicit even in a single-line draft.
func (line inputLine) mixedCommand(ctx context.Context, k *ada.Kernel, command, arg string) bool {
	switch command {
	case "/exit":
		return arg != "" || len(line.images) != 0 || strings.Contains(line.text, "\n")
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
		return true, lineSetting(ctx, k, strings.TrimPrefix(command, "/"), first, scope, out)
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
		return sessionCommand(ctx, k, id, command, arg, out)
	}
	return true, nil
}

func lineSetting(ctx context.Context, k *ada.Kernel, key, value, scope string, out io.Writer) error {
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
		confirmation = fmt.Sprintf("model → %s (%s)", value, meta.API)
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
	provider := replLoginProvider(cfg, arg)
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
	gateway := cfg.ExternalProvider(provider) || ada.IsGatewayLogin(provider)
	if in.editor != nil {
		in.editor.discardLoginInput(ctx)
		// Keep echo disabled for a split paste until the first login prompt
		// has read its answer. Browser sign-in does not read a terminal line.
		if !gateway || in.editor.loginPrefix == "" {
			in.editor.close()
		}
	}
	terminalStatus(out).blocked("auth")
	if gateway {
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
		resumeSessionModel(ctx, k, next.ID)
		fmt.Fprintln(out, "switched to", next.ID)
		return true, nil
	case "/tree":
		if *id == "" {
			return true, errors.New("no session yet")
		}
		return true, printTree(k.Store, k.CWD, *id, out)
	case "/rewind":
		if *id == "" {
			return true, errors.New(rewindUsage)
		}
		args := strings.FieldsFunc(arg, func(r rune) bool { return strings.ContainsRune(terminalWhitespace, r) })
		var opt options
		cmd := opt.rewindCommand()
		if err := cmd.ParseFlags(args); err != nil {
			return true, err
		}
		if cmd.ValidateArgs(cmd.Flags().Args()) != nil {
			return true, errors.New(rewindUsage)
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
	rewindUsage = "usage: /rewind <event-id> [--no-files] [--force]"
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
