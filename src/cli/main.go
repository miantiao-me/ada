package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

func Run(parent context.Context, args []string, in *os.File, out, stderr io.Writer) (status int) {
	// Keep the terminal's restore token out of child processes.
	_ = os.Unsetenv("OSC7577_TOKEN")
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
	if len(args) == 1 && (args[0] == "-v" || args[0] == "--version") {
		return printCommandOutput(out, stderr, "ada "+ada.Version+"\n")
	}
	if len(args) == 1 && args[0] == "--licenses" {
		return printCommandOutput(out, stderr, "MIT\nApache-2.0\nUnicode-3.0\nICU\nBSD-3-Clause\n")
	}
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		return printCommandOutput(out, stderr, usage)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return finish(err)
	}
	cwd, err = ada.ResolvePath(cwd, cwd)
	if err != nil {
		return finish(err)
	}
	if len(args) > 0 && args[0] == "trust" {
		return finish(ada.ManageTrust(cwd, args[1:], out))
	}
	serveToken := os.Getenv("ADA_SERVE_TOKEN")
	_ = os.Unsetenv("ADA_SERVE_TOKEN")
	cfg, err := ada.LoadCLIConfig(cwd)
	if err != nil {
		return usageError(err)
	}
	opt, err := parse(args, &cfg)
	if err != nil {
		return usageError(err)
	}
	switch opt.command {
	case "waits", "export", "doctor", "models", "sessions", "log", "mcp":
		if opt.command == "mcp" && len(opt.args) > 0 && opt.args[0] != "list" && opt.args[0] != "--json" {
			break
		}
		if slices.Contains(opt.args, "--json") {
			opt.output = "json"
			opt.args = slices.DeleteFunc(opt.args, func(arg string) bool { return arg == "--json" })
		}
		if opt.output == "stream-json" {
			return usageError(errors.New("use --json for management commands"))
		}
	}
	switch opt.command {
	case "help":
		return printCommandOutput(out, stderr, usage)
	case "version":
		return printCommandOutput(out, stderr, "ada "+ada.Version+"\n")
	case "secret":
		if len(opt.args) != 2 || opt.args[0] != "set" {
			fmt.Fprintln(stderr, "usage: ada secret set <name>   (value is read from stdin)")
			return 2
		}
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
	if opt.source == filePrompt {
		opt.prompt, err = readPromptFile(in, opt.prompt)
		if err != nil {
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
		check := len(opt.args) > 0 && opt.args[0] == "--check"
		if err := Update(ctx, out, stderr, check); err != nil {
			if ctx.Err() == context.Canceled {
				return 130
			}
			fmt.Fprintln(stderr, "ada update:", ada.Redact(err.Error()))
			return 1
		}
		return 0
	}
	if (opt.command == "" || opt.command == "acp" || opt.command == "serve" || opt.command == "mcp") && cfg.ProjectExtensionsSkipped(cwd) {
		fmt.Fprintln(stderr, "Project extensions skipped. Review .ada/ and run ada trust to enable them.")
	}
	cfg.SkipProviderScripts = opt.noPlugins
	kernelOptions := ada.OpenOptions{ValidateProviders: true, SkipMCPConfig: true}
	switch opt.command {
	case "":
		kernelOptions.SkipMCPConfig = false
		kernelOptions.NotificationSchedule = ada.NotificationsDuringTurns
		kernelOptions.ReportTerminalStalls = true
		kernelOptions.OrderedTurnEvents = true
		kernelOptions.ModelContext = ctx
	case "serve", "acp":
		kernelOptions.OrderedTurnEvents = true
		kernelOptions.ModelContext = ctx
		if opt.command == "acp" && len(opt.args) > 0 && opt.args[0] == "login" {
			opt.command, opt.args = "login", opt.args[1:]
		} else {
			kernelOptions.SkipMCPConfig = false
			kernelOptions.TerminalAuthPath, _ = os.Executable()
		}
	case "mcp":
		kernelOptions.SkipMCPConfig = len(opt.args) > 0 && isMCPHelp(opt.args[0])
	case "models", "replay":
		kernelOptions.LazyModelCatalog = opt.command == "models"
		kernelOptions.ModelContext = ctx
	}
	db := opt.db
	if opt.command == "doctor" {
		// The sessions check opens the configured database and reports any failure in-band.
		db = ":memory:"
	}
	k, err := ada.OpenWithOptions(cwd, db, cfg, kernelOptions)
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
	startPlugins := func() func() {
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
	switch opt.command {
	case "login", "logout", "usage":
		dst := out
		if opt.command == "logout" {
			dst = stderr
		}
		if err := subscriptionCommand(ctx, k.Config, opt.command, opt.args, dst, loginInput{file: in}); err != nil {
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
		return 0
	case "doctor":
		return runDoctor(ctx, k, opt, out, stderr)
	case "serve":
		unsubscribe := startPlugins()
		defer unsubscribe()
		return finish(serveACP(ctx, k, opt.args[0], stderr, serveToken))
	case "acp":
		unsubscribe := startPlugins()
		defer unsubscribe()
		return finish(k.RPC(ctx, in, out))
	case "export":
		if len(opt.args) < 1 || len(opt.args) > 2 {
			return usageError(errors.New("usage: ada export <session> [markdown|json|html]"))
		}
		format := opt.output
		if len(opt.args) == 2 {
			format = opt.args[1]
		}
		text, err := k.ExportSession(opt.args[0], format)
		if err != nil {
			return finish(err)
		}
		_, err = fmt.Fprintln(out, text)
		return finish(err)
	case "sessions":
		if len(opt.args) == 1 && opt.args[0] == "--live" {
			return finish(liveSessions(k, out, opt.output == "json"))
		}
		if len(opt.args) > 0 {
			return usageError(errors.New("usage: ada sessions [--live] [--json]"))
		}
		if opt.output == "json" {
			return finish(sessionJSON(k, out))
		}
		return finish(listSessions(k.Store, out, stderr))
	case "waits":
		if len(opt.args) > 0 {
			return usageError(errors.New("usage: ada waits [--json]"))
		}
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
		if len(opt.args) < 1 || len(opt.args) > 2 {
			return usageError(errors.New("usage: ada fork SESSION [EVENT] or ada clone SESSION"))
		}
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
		target, files, force := rewindOptions(opt.args)
		if target == "" {
			fmt.Fprintln(stderr, "usage: ada rewind <event-id> [-s session] [--no-files] [--force]")
			return 2
		}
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
		r, err := k.Rewind(event.Session, event.ID, files, force)
		if err != nil {
			return finish(err)
		}
		fmt.Fprintf(out, "session %s head → %s (%s)\n", event.Session, ada.ShortID(event.ID), event.Kind)
		if summary := r.Summary(k.CWD); summary != "" {
			fmt.Fprintln(out, summary)
		}
		if len(r.Conflicts) > 0 || len(r.Failed) > 0 {
			return 1
		}
		return 0
	case "log":
		if len(opt.args) > 1 {
			return usageError(errors.New("usage: ada log [session] [--json]"))
		}
		id := opt.session
		if len(opt.args) > 0 {
			id = opt.args[0]
		}
		if opt.output == "json" {
			return finish(logJSON(k, id, out))
		}
		return finish(printTree(k.Store, id, out))
	case "checkpoint":
		if len(opt.args) < 2 {
			fmt.Fprintln(stderr, "usage: ada checkpoint export <session> [file] | ada checkpoint import <file>")
			return 2
		}
		if opt.args[0] != "export" && opt.args[0] != "import" {
			fmt.Fprintln(stderr, "usage: ada checkpoint export|import ...")
			return 2
		}
		return finish(checkpoint(ctx, k, opt.args, opt.db, out, stderr))
	case "models":
		return listModels(ctx, k.Config, opt.args, out, stderr, opt.output == "json")
	case "mcp":
		if opt.output == "json" {
			if len(opt.args) > 1 || (len(opt.args) == 1 && opt.args[0] != "list") {
				return usageError(errors.New("usage: ada mcp list [--json]"))
			}
			return finish(json.NewEncoder(out).Encode(k.MCPServers()))
		}
		return runMCPCommand(ctx, k, opt.args, out, stderr, finish)
	case "replay":
		if len(opt.args) == 0 {
			fmt.Fprintln(stderr, "usage: ada replay <session> [--plugin a.js ...] [--vs b.js ...] [--deep]")
			return 2
		}
		var b []string
		deep := false
		for i := 1; i < len(opt.args); i++ {
			switch opt.args[i] {
			case "--deep":
				deep = true
			case "--vs":
				if b == nil {
					b = []string{}
				}
				if i+1 < len(opt.args) {
					i++
					b = append(b, opt.args[i])
				}
			}
		}
		if err := k.Replay(ctx, opt.args[0], opt.plugins, b, deep, out); err != nil {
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
	unsubscribe := startPlugins()
	unsubscribe()
	id := opt.session
	if id == "" && opt.continuing {
		if sessions, err := k.Store.List(cwd, "", 1); err == nil && len(sessions) > 0 {
			id = sessions[0].ID
		}
	}
	if id != "" {
		s, err := k.Store.Session(id)
		if err != nil {
			if errors.Is(err, ada.ErrNotFound) {
				return finish(fmt.Errorf("no session %s", id))
			}
			return finish(err)
		}
		id = s.ID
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
	if opt.recover && (id == "" || opt.prompt != "" || len(opt.files)+len(opt.images) > 0) {
		return usageError(errors.New("--recover requires a saved session without new input"))
	}
	if opt.prompt != "" || opt.recover {
		if id == "" {
			s, err := k.NewSession("")
			if err != nil {
				return finish(err)
			}
			id = s.ID
		}
		p, err := opt.oneShotPrompt(k, id, cwd, in, stderr)
		if err != nil {
			return usageError(err)
		}
		return oneShot(ctx, k, id, p, opt.output, opt.noSave, in, out, stderr)
	}
	if len(opt.files) > 0 || len(opt.images) > 0 {
		flag := "--image"
		if len(opt.files) > 0 {
			flag = "--file"
		}
		return usageError(fmt.Errorf("%s needs a prompt (-p or --prompt-file)", flag))
	}
	if managedUpdateCommand() == "" {
		backgroundUpdate(cfg.AutoUpdate)
		defer reportUpdate(stderr)
	}
	stopInterrupt()
	k.RefreshCatalogInBackground(nil)
	return lineLoop(parent, k, id, opt.noSave, in, out, stderr)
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
