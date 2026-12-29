package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

func Run(parent context.Context, args []string, in *os.File, out, stderr io.Writer) (status int) {
	resumeToken := takeResumeToken()
	var checkedOutput *commandOutput
	usageError := func(err error) int { fmt.Fprintln(stderr, "ada:", ada.Redact(err.Error())); return 2 }
	finish := func(err error) int {
		if err == nil {
			return 0
		}
		if checkedOutput == nil || checkedOutput.err == nil {
			fmt.Fprintln(stderr, "ada:", ada.Redact(err.Error()))
		}
		return 1
	}
	if len(args) > 0 && args[0] == "__sandbox" {
		return finish(ada.RunSandbox(args[1:]))
	}
	if len(args) > 0 && args[0] == "__update" {
		if len(args) != 2 {
			return 2
		}
		ctx, stopInterrupt := signal.NotifyContext(parent, os.Interrupt)
		defer stopInterrupt()
		if err := runBackgroundUpdate(ctx, args[1]); err != nil {
			return 1
		}
		return 0
	}
	opt, err := parse(args)
	if err != nil {
		return usageError(err)
	}
	switch opt.command {
	case "version":
		return printCommandOutput(out, stderr, "ada "+ada.Version+"\n")
	case "licenses":
		return printCommandOutput(out, stderr, "MIT\nApache-2.0\nUnicode-3.0\nICU\nBSD-3-Clause\n")
	case "help":
		return printCommandOutput(out, stderr, opt.help)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return finish(err)
	}
	cwd, err = ada.ResolvePath(cwd, cwd)
	if err != nil {
		return finish(err)
	}
	serveToken := os.Getenv("ADA_SERVE_TOKEN")
	_ = os.Unsetenv("ADA_SERVE_TOKEN")
	if opt.command == "trust" {
		return finish(ada.ManageTrust(cwd, opt.args, out))
	}
	// An explicit plugin is chosen at launch, even when /resume changes projects.
	for i, path := range opt.plugins {
		opt.plugins[i] = ada.AbsoluteFilePath(cwd, path)
	}
	var store *ada.Store
	if opt.command == "" && (opt.session != "" || opt.continuing) {
		store, err = ada.OpenStore(opt.db)
		if err != nil {
			return finish(err)
		}
		defer func() {
			if store != nil {
				store.Close()
			}
		}()
		if opt.continuing {
			recent, err := store.Recent(cwd, 1)
			if err != nil {
				return finish(err)
			}
			if len(recent) == 0 {
				return finish(errors.New("no session here to continue (see ada sessions --all)"))
			}
			opt.session = recent[0].ID
		}
		s, err := savedSession(store, cwd, opt.session)
		if err != nil {
			return finish(err)
		}
		if s.CWD != cwd && opt.output == "text" && (opt.prompt != "" || opt.promptFile != "" || opt.recover) {
			fmt.Fprintln(stderr, "ada: resuming in", plain(s.CWD))
		}
		opt.session, cwd = s.ID, s.CWD
	}
	cfg, err := opt.config(cwd)
	if err != nil {
		return usageError(err)
	}
	switch opt.command {
	case "secret":
		data, err := io.ReadAll(io.LimitReader(in, 1<<20+1))
		if err != nil || len(data) > 1<<20 {
			return finish(errors.New("could not read stdin"))
		}
		value := strings.TrimRight(string(data), "\r\n")
		if value == "" {
			return finish(errors.New("empty secret"))
		}
		path, err := ada.SaveSecret(opt.args[1], value)
		if err != nil {
			return finish(errors.New("could not store the secret: the OS keychain refused it and the fallback file is not writable"))
		}
		if path == "" {
			path = "the OS keychain"
		}
		fmt.Fprintf(stderr, "stored %s in %s\n", opt.args[1], path)
		return 0
	}
	switch opt.command {
	case "export", "sessions", "log", "rewind", "checkpoint", "doctor", "models", "replay":
		checkedOutput = &commandOutput{Writer: out}
		out = checkedOutput
		defer func() {
			if checkedOutput.err != nil {
				prefix := "error:"
				if opt.command == "replay" {
					prefix = "ada replay:"
				}
				status = outputStatus(stderr, prefix, checkedOutput.err)
			}
		}()
	}
	if opt.command == "" {
		if err := opt.readInput(in, cwd); err != nil {
			return usageError(err)
		}
	}
	if managedUpdateCommand() == "" {
		cleanupUpdateBinary()
	}

	// Keep the default SIGINT action while reading stdin since canceling a context cannot unblock that read.
	ctx, stopInterrupt := signal.NotifyContext(parent, os.Interrupt)
	defer stopInterrupt()
	if opt.command == "update" {
		if err := Update(ctx, out, stderr, opt.check); err != nil {
			if ctx.Err() == context.Canceled {
				return 130
			}
			fmt.Fprintln(stderr, "ada update:", ada.Redact(err.Error()))
			return 1
		}
		return 0
	}
	kernelOptions := ada.OpenOptions{ValidateProviders: true, SkipMCPConfig: true}
	switch opt.command {
	case "":
		kernelOptions = promptOptions(ctx)
	case "serve", "acp":
		if opt.command == "acp" {
			kernelOptions.TerminalAuthPath, _ = os.Executable()
		}
		kernelOptions.OrderedTurnEvents = true
		kernelOptions.ModelContext = ctx
		kernelOptions.SkipMCPConfig = false
	case "mcp":
		kernelOptions.SkipMCPConfig = false
	case "models", "replay":
		kernelOptions.LazyModelCatalog = opt.command == "models"
		kernelOptions.ModelContext = ctx
	}
	db := opt.db
	if opt.command == "doctor" {
		// The sessions check opens the configured database and reports any failure in-band.
		db = ":memory:"
	}
	if !kernelOptions.SkipMCPConfig && cfg.ProjectExtensionsSkipped(cwd) {
		fmt.Fprintln(stderr, "Project extensions skipped. Review .ada/ and run ada trust to enable them.")
	}
	var k *ada.Kernel
	if store != nil {
		k, err = store.OpenKernel(cwd, cfg, kernelOptions)
		store = nil
	} else {
		k, err = ada.OpenWithOptions(cwd, db, cfg, kernelOptions)
	}
	if err != nil {
		if opt.command == "models" && ctx.Err() == context.Canceled {
			return 130
		}
		if opt.command == "acp" {
			if _, invalid := errors.AsType[ada.MCPConfigError](err); invalid {
				fmt.Fprintln(stderr, "ada acp:", ada.Redact(err.Error()))
				return 1
			}
		}
		return finish(err)
	}
	defer k.Close()
	k.PluginPaths = opt.plugins
	k.DisablePlugins = opt.noPlugins
	scope := cwd
	if opt.all {
		scope = ""
	}
	switch opt.command {
	case "login", "logout", "usage":
		dst := out
		if opt.command == "logout" && len(opt.args) != 0 {
			dst = stderr
		}
		if opt.command == "login" && len(opt.args) != 0 && opt.args[0] != "help" {
			report := terminalStatus(stderr)
			report.blocked("auth")
			defer func() { report.finish(ada.Result{IsError: status != 0}, ctx.Err()) }()
		}
		if err := subscriptionCommand(ctx, k.Config, opt, dst, loginInput{file: in}); err != nil {
			if invalid, ok := errors.AsType[subscriptionArgumentError](err); ok {
				fmt.Fprintln(stderr, invalid)
				return 2
			}
			if _, signedOut := errors.AsType[ada.SubscriptionSignedOutError](err); signedOut {
				fmt.Fprintln(stderr, err)
				return 1
			}
			return finish(err)
		}
		if opt.command == "login" && len(opt.args) == 1 && opt.args[0] != "help" {
			return finish(loginInput{file: in}.chooseModel(ctx, k, opt.args[0], dst))
		}
		return 0
	case "doctor":
		return runDoctor(ctx, k, opt, out, stderr)
	case "serve":
		unsubscribe := startPlugins(ctx, k, stderr)
		defer unsubscribe()
		return finish(serveACP(ctx, k, opt.args[0], stderr, serveToken))
	case "acp":
		unsubscribe := startPlugins(ctx, k, stderr)
		defer unsubscribe()
		return finish(k.RPC(ctx, in, out))
	case "export":
		format := "markdown"
		if opt.output == "json" {
			format = "json"
		} else if len(opt.args) == 2 {
			format = opt.args[1]
		}
		text, err := k.ExportSession(opt.args[0], format)
		if err != nil {
			return finish(err)
		}
		_, err = fmt.Fprintln(out, text)
		return finish(err)
	case "sessions":
		if opt.live {
			return finish(liveSessions(k, scope, out, opt.output == "json"))
		}
		if opt.output == "json" {
			return finish(sessionJSON(k, scope, out))
		}
		return finish(listSessions(k.Store, scope, out, stderr))
	case "waits":
		waits, err := k.Store.Waiting(ctx)
		if err != nil {
			return finish(err)
		}
		if opt.output == "json" {
			return finish(json.NewEncoder(out).Encode(waits))
		}
		for _, w := range waits {
			fmt.Fprintln(out, w["sessionId"], plain(wire.Str(w["reason"])), plain(wire.Str(w["until"])))
		}
		return 0
	case "fork", "clone":
		target := ""
		if len(opt.args) == 2 {
			target = opt.args[1]
		}
		next, err := k.Branch(ctx, opt.args[0], target, opt.command == "clone", false)
		if err == nil {
			fmt.Fprintln(out, next.ID)
		}
		return finish(err)
	case "rewind":
		target := opt.args[0]
		event, err := k.Store.ResolveEvent(target)
		if errors.Is(err, ada.ErrNotFound) {
			return finish(fmt.Errorf("no event %s", target))
		}
		if err != nil {
			return finish(err)
		}
		if opt.session != "" {
			s, err := k.Store.Session(opt.session)
			if err != nil || s.ID != event.Session {
				return finish(errors.New("that event belongs to another session"))
			}
		}
		r, err := k.Rewind(event.Session, event.ID, !opt.noFiles, opt.force)
		if err != nil {
			return finish(err)
		}
		fmt.Fprintf(out, "session %s head → %s (%s)\n", event.Session, ada.ShortID(event.ID), event.Kind)
		if summary := r.Summary(k.CWD); summary != "" {
			fmt.Fprintln(out, summary)
		}
		if hint := r.RetryHint("ada rewind"); hint != "" {
			fmt.Fprintln(out, hint)
		}
		if len(r.Conflicts) > 0 || len(r.Failed) > 0 {
			return 1
		}
		return 0
	case "log":
		id := opt.session
		if len(opt.args) > 0 {
			id = opt.args[0]
		}
		if opt.output == "json" {
			return finish(logJSON(k, scope, id, out))
		}
		return finish(printTree(k.Store, scope, id, out))
	case "checkpoint":
		return finish(checkpoint(ctx, k, opt.args, opt.db, out, stderr))
	case "models":
		return listModels(ctx, k.Config, opt, out, stderr)
	case "mcp":
		if opt.output == "json" {
			return finish(json.NewEncoder(out).Encode(k.MCPServers()))
		}
		return runMCPCommand(ctx, k, opt, out, finish)
	case "replay":
		if err := k.Replay(ctx, opt.args[0], opt.plugins, opt.vs, opt.deep, out); err != nil {
			if checkedOutput.err != nil {
				return 1
			}
			if ctx.Err() == context.Canceled {
				return 130
			}
			if report, ok := errors.AsType[*ada.ReplayError](err); ok {
				for _, detail := range report.Details {
					fmt.Fprintln(stderr, ada.Redact(detail))
				}
				return 1
			}
			if errors.Is(err, ada.ErrReplayNoUserTurns) {
				fmt.Fprintln(stderr, "ada replay:", err)
				return 1
			}
			return finish(err)
		}
		return 0
	case "":
	default:
		return finish(fmt.Errorf("unknown command %q", opt.command))
	}
	// Plugins take their startup configuration before a saved model is restored.
	unsubscribe := startPlugins(ctx, k, stderr)
	unsubscribe()
	id := opt.session
	opt.defaults = new(k.Config)
	if id != "" {
		if err := opt.restoreSettings(k, id); err != nil {
			return finish(err)
		}
		if !opt.recover && k.Interrupted(id) {
			fmt.Fprintln(stderr, "ada: the previous turn was interrupted. Check tool effects before continuing. No actions were retried.")
		}
		if !opt.modelSet {
			if unavailable := k.ResumeModel(ctx, id, &k.Config); unavailable != "" {
				fmt.Fprintf(stderr, "\x1b[2m[session was on %s, which is no longer available; using %s]\x1b[0m\n",
					plain(ada.Redact(unavailable)), k.Config.Model)
			}
			k.SetReportModel(k.Config.Model, k.Config.Effort, k.Config.FastMode())
		}
	}
	if opt.recover && id == "" {
		return usageError(errors.New("--recover requires a saved session without new input"))
	}
	if opt.prompt != "" || opt.recover {
		p, err := opt.oneShotPrompt(k)
		if err != nil {
			return usageError(err)
		}
		return oneShot(ctx, k, id, p, opt, in, out, stderr)
	}
	if managedUpdateCommand() == "" {
		backgroundUpdate(cfg.AutoUpdate)
		defer reportUpdate(stderr)
	}
	stopInterrupt()
	k.RefreshCatalogInBackground(nil)
	return lineLoop(parent, k, id, opt, in, out, stderr, resumeToken)
}

func newPromptSession(ctx context.Context, k *ada.Kernel, p ada.Prompt) (string, error) {
	// Slash commands can select their own model.
	if !strings.HasPrefix(p.Text, "/") {
		cfg, _, err := k.EffectiveConfig(ctx, k.CWD, k.Config)
		if err != nil {
			return "", err
		}
		if err = cfg.CheckPromptAccess(k.CWD, p); err != nil {
			return "", err
		}
	}
	session, err := k.NewSession("")
	return session.ID, err
}

func savedSession(store *ada.Store, cwd, ref string) (ada.Session, error) {
	s, err := store.Session(ref)
	if errors.Is(err, ada.ErrNotFound) {
		return s, fmt.Errorf("no session %s", plain(ref))
	}
	if err != nil {
		return s, err
	}
	s.CWD, err = ada.ResolvePath(cwd, s.CWD)
	return s, err
}

func promptOptions(ctx context.Context) ada.OpenOptions {
	return ada.OpenOptions{
		ValidateProviders: true, NotificationSchedule: ada.NotificationsDuringTurns,
		ReportTerminalStalls: true, OrderedTurnEvents: true, ModelContext: ctx,
	}
}

func startPlugins(ctx context.Context, k *ada.Kernel, stderr io.Writer) func() {
	emit := func(u ada.Update) { printNotice(stderr, u) }
	unsubscribe := k.SubscribeNotices(emit)
	unsubscribeErrors := k.Subscribe(func(u ada.Update) {
		if u.SessionID == "" && u.Kind == "error" {
			emit(u)
		}
	})
	defer unsubscribeErrors()
	k.StartPlugins(ctx)
	return unsubscribe
}

// Keep write failures from commands that format output through the kernel.
type commandOutput struct {
	io.Writer
	err error
}

func (o *commandOutput) Write(p []byte) (int, error) {
	if o.err != nil {
		return 0, o.err
	}
	n, err := o.Writer.Write(p)
	o.err = err
	return n, err
}

// MCP and subscription commands base their exit status on the request outcome.
type bestEffortOutput struct{ io.Writer }

func (o bestEffortOutput) Write(p []byte) (int, error) {
	_, _ = o.Writer.Write(p)
	return len(p), nil
}

func printCommandOutput(out, stderr io.Writer, text string) int {
	_, err := io.WriteString(out, text)
	return outputStatus(stderr, "error:", err)
}

func outputStatus(stderr io.Writer, prefix string, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, prefix, "WriteFailed")
	return 1
}
