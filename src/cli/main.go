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
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

var usage = `ada — a headless agent for the CLI and ACP

usage:
  ada [flags]                      read prompts one line at a time
  ada [flags] -p "prompt"          one-shot: run a turn, print the answer, exit
  ada [flags] --prompt-file <path> one-shot: read the prompt from a file (or - for stdin)
        [--output-format text|json|stream-json] [--file file ...] [--image file ...]
  ada export <session> [markdown|json|html]
  ada --recover -s <session>       continue an interrupted task at a safe boundary
  ada sessions [--live]            list recent or live sessions
  ada waits [--json]               show saved tasks waiting for time or input
  ada fork <session> [event]       copy a conversation up to an event
  ada clone <session>              copy all conversation branches
  ada log [session]                show a session's event tree (● on head path, ◉ head)
  ada rewind <event> [-s session] [--no-files] [--force]
                                  move the head to an earlier event and restore the files
                                  ada wrote since (next turn branches)
  ada checkpoint export <session> [file]
  ada checkpoint import <file>     restore a session exported elsewhere
  ada replay <session> [--plugin a.js ...] [--vs b.js ...] [--deep]
                                  re-run a recorded session against other plugins
  ada serve [port|loopback:port]   authenticated ACP over HTTP and SSE (default ` + defaultServeAddress + `)
  ada trust [list|revoke]          manage project plugin and MCP trust
  ada acp                          ACP v1/v2 over stdio for editors and automation
  ada secret set <name>            store a secret in the OS keychain (reads stdin)
  ada mcp list|login|logout [server]
                                  MCP servers and their status; OAuth login for HTTP servers
  ada login [` + subscriptionOptions + `]    sign in to a subscription or gateway
  ada logout <` + subscriptionOptions + `>   remove a saved sign-in
  ada usage [` + subscriptionOptions + `] [--json]  usage, limits and balances
  ada models [query] [--refresh]   list models (built-in + ada's catalog); --refresh re-downloads
  ada doctor [area ...] [--deep]   check models, mcp, plugins, skills, sandbox, sessions, runtime
                                  --deep also connects to servers and runs plugins
  add --json to doctor, sessions, log, models or mcp list for structured output
  ada update [--check]             update Ada or show the package manager command

flags:
      --licenses       list bundled license names
  -s, --session <id>   resume a session          -c, --continue   resume the latest session
      --no-save        ephemeral session: in-memory store, nothing saved to disk
      --prompt-file <p> read one-shot prompt from a file (or - for stdin)
  -y, --yes            auto mode: a reviewer model approves or blocks risky calls
      --yolo           approve every call, unreviewed
      --read-only      deny writes, shell and MCP
  -m, --model <ref>    provider/model (default ` + ada.DefaultModel + `), e.g.
                       openai/gpt-6.2-sol, google/gemini-pro-latest, opencode/claude-opus-5-5
      --effort <lvl>   low|medium|high|xhigh|max (default high)
      --fast           faster output at premium pricing on supported models
      --no-net         deny outbound network to shell / MCP children
      --sandbox <m>    on|require|off (default off)
      --write-root <d> extra writable root (repeatable)
      --plugin <file>  load a plugin (repeatable); --no-plugins skips external scripts
      --profile <name> use an agent profile for the task
      --steer-stdin    read guidance from stdin, one line at a time during -p
      --schema <json>  require a JSON answer matching this schema
      --workspace <dir> add another writable workspace (repeatable)
      --max-tools N    limit tool calls per task
      --max-steps N    limit model steps per task
      --token-budget N limit total tokens per task
      --timeout-ms N   set a task deadline
      --budget-usd N   limit task cost in USD
      --db <path>      event store (default ~/.local/share/ada/ada.db)
`

type options struct {
	steerStdin                              bool
	recover                                 bool
	command                                 string
	args                                    []string
	session                                 string
	prompt                                  string
	promptFile                              string
	output                                  string
	db                                      string
	noSave, continuing, noPlugins, modelSet bool
	promptSet, promptFileSet, sessionSet    bool
	dbSet                                   bool
	plugins, files, images                  []string
}

func parse(args []string, c *ada.Config) (options, error) {
	var task ada.TaskOptions
	o := options{output: "text", db: ada.DefaultDB(), modelSet: os.Getenv("ADA_MODEL") != ""}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var err error
		value := func() string {
			i++
			if i == len(args) {
				err = fmt.Errorf("%s needs a value", arg)
				return ""
			}
			return args[i]
		}
		switch arg {
		case "--web":
			return o, errors.New("unknown option --web")
		case "-h", "--help":
			o.command = "help"
			return o, nil
		case "-v", "--version":
			o.command = "version"
			return o, nil
		case "-p", "--print":
			o.prompt, o.promptSet = value(), true
		case "--prompt-file":
			o.promptFile, o.promptFileSet = value(), true
		case "--output-format":
			o.output = value()
			if err == nil && o.output != "text" && o.output != "json" && o.output != "stream-json" {
				return o, errors.New("--output-format must be text, json or stream-json")
			}
		case "-s", "--session":
			o.session, o.sessionSet = value(), true
		case "-m", "--model":
			c.Model, o.modelSet = value(), true
		case "--effort":
			c.Effort = value()
		case "--sandbox":
			c.Sandbox = ada.ParseSandboxMode(value())
			if err == nil && c.Sandbox == "" {
				return o, errors.New("--sandbox must be on|require|off")
			}
		case "--db":
			o.db, o.dbSet = value(), true
		case "--steer-stdin":
			o.steerStdin = true
		case "--recover":
			o.recover = true
		case "--profile":
			task.Profile = value()
		case "--schema":
			task.Schema = json.RawMessage(value())
		case "--max-tools", "--max-steps", "--token-budget", "--timeout-ms":
			v, e := strconv.Atoi(value())
			if e != nil || v <= 0 {
				return o, fmt.Errorf("%s requires a positive integer", arg)
			}
			switch arg {
			case "--max-tools":
				task.MaxTools = v
			case "--max-steps":
				task.MaxSteps = v
			case "--token-budget":
				task.MaxTokens = v
			case "--timeout-ms":
				task.TimeoutMS = v
			}
		case "--budget-usd":
			v, e := strconv.ParseFloat(value(), 64)
			if e != nil || !(v > 0 && v < 1e15) {
				return o, errors.New("invalid cost budget")
			}
			task.BudgetUSD = v
		case "--workspace":
			path := value()
			if path == "" {
				return o, errors.New("--workspace requires a directory")
			}
			absolute, e := filepath.Abs(path)
			if e != nil {
				return o, e
			}
			info, e := os.Stat(absolute)
			if e != nil || !info.IsDir() {
				return o, fmt.Errorf("invalid workspace %q", path)
			}
			c.WriteRoots = append(c.WriteRoots, absolute)
		case "--write-root":
			c.WriteRoots = append(c.WriteRoots, value())
		case "--plugin":
			o.plugins = append(o.plugins, value())
		case "--file":
			o.files = append(o.files, value())
		case "--image":
			o.images = append(o.images, value())
		case "-c", "--continue":
			o.continuing = true
		case "--no-save":
			o.noSave = true
		case "--no-plugins":
			o.noPlugins = true
		case "-y", "--yes":
			c.PermissionMode = "auto"
		case "--yolo":
			c.PermissionMode = "yolo"
		case "--read-only":
			c.PermissionMode = "read-only"
		case "--fast":
			c.Fast = true
		case "--no-net":
			c.Network = false
		default:
			if o.command == "" && !o.promptSet && !o.promptFileSet && !strings.HasPrefix(arg, "-") {
				o.command = arg
			} else {
				o.args = append(o.args, arg)
			}
		}
		if err != nil {
			return o, err
		}
	}
	c.Task = task.WithDefaults(c.Task)
	if o.steerStdin && !o.promptSet {
		return o, errors.New("--steer-stdin requires -p")
	}
	if o.noSave {
		if o.continuing {
			return o, errors.New("--no-save cannot be used with --continue (-c)")
		}
		if o.sessionSet {
			return o, errors.New("--no-save cannot be used with --session (-s)")
		}
		if o.dbSet {
			return o, errors.New("--no-save cannot be used with --db")
		}
		o.db = ":memory:"
	}
	if o.promptSet && o.promptFileSet {
		return o, errors.New("cannot use both -p and --prompt-file")
	}
	if o.promptSet && strings.Trim(o.prompt, terminalWhitespace) == "" {
		return o, errors.New("prompt is empty")
	}
	if o.promptFileSet && (o.command != "" || len(o.args) > 0) {
		return o, errors.New("cannot combine --prompt-file with positional arguments")
	}
	if o.promptFileSet && o.promptFile == "" {
		return o, errors.New("--prompt-file needs a path")
	}
	if c.Sandbox != "on" && c.Sandbox != "off" && c.Sandbox != "require" {
		return o, fmt.Errorf("invalid sandbox mode %s", c.Sandbox)
	}
	switch o.command {
	case "rpc":
		o.command = "acp"
	case "serve":
		addr, err := serveAddress(o.args)
		if err != nil {
			return o, err
		}
		o.args = []string{addr}
	case "", "waits", "fork", "clone", "export", "sessions", "log", "rewind", "checkpoint", "doctor", "secret", "acp", "replay", "models", "update", "mcp", "login", "logout", "usage":
	default:
		o.prompt = strings.Join(append([]string{o.command}, o.args...), " ")
		o.command = ""
		o.args = nil
	}
	return o, nil
}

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
	if opt.promptFileSet {
		opt.prompt, err = readPromptFile(in, opt.promptFile)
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
		p := ada.Prompt{Text: opt.prompt, Recover: opt.recover}
		for _, f := range opt.images {
			block, err := ada.ImageFile(f)
			if err != nil {
				return usageError(err)
			}
			p.Blocks = append(p.Blocks, block)
		}
		for _, file := range opt.files {
			block, err := ada.Attachment(cwd, file)
			if err != nil {
				// Ada's file lookup on macOS reports a non-directory path component as missing.
				if runtime.GOOS == "darwin" && errors.Is(err, syscall.ENOTDIR) {
					err = os.ErrNotExist
				}
				return usageError(ada.FileError("attach", file, err))
			}
			p.Blocks = append(p.Blocks, block)
		}
		if opt.steerStdin {
			start := sync.OnceFunc(func() { go readSteering(k, id, in, stderr) })
			p.OnTask = func(phase string) {
				if phase == "running" {
					start()
				}
			}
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

func readPromptFile(in io.Reader, path string) (string, error) {
	const limit = 16 << 20
	maxBytes := limit
	source := "prompt from stdin"
	if path != "-" {
		f, err := os.Open(path)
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

func readSteering(k *ada.Kernel, id string, in io.Reader, stderr io.Writer) {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(nil, 65538)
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

func oneShot(ctx context.Context, k *ada.Kernel, id string, p ada.Prompt, format string, ephemeral bool, in *os.File, out, stderr io.Writer) int {
	// The one-shot summary names the session model even when the command pins a model.
	model := k.Config.Model
	client := newLineClient(out, stderr)
	var jsonLine bytes.Buffer
	enc := json.NewEncoder(&jsonLine)
	enc.SetEscapeHTML(false)
	emitJSON := func(value any) error {
		jsonLine.Reset()
		if err := enc.Encode(value); err != nil {
			return err
		}
		_, err := io.WriteString(out, wire.EscapeJSONControls(jsonLine.String()))
		return err
	}
	var printMu sync.Mutex
	finished := false
	if format == "text" && p.OnTask == nil {
		p.Approve = cliApproval(in, stderr)
		p.Question = cliQuestion(in, stderr)
	}
	p.Emit = func(u ada.Update) {
		printMu.Lock()
		defer printMu.Unlock()
		if finished || u.BeforeTurnStart {
			return
		}
		if format == "stream-json" {
			_ = emitJSON(streamEvent(u))
		}
		if format == "text" {
			client.emit(u)
		}
	}
	if format != "json" {
		unsubscribe := k.SubscribeNotices(p.Emit)
		defer unsubscribe()
	}
	r, err := terminalPrompt(ctx, k, id, p)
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
		writeErr := emitJSON(struct {
			ada.Result
			Cost json.Number `json:"cost_usd"`
		}{Result: r, Cost: decimalJSON(r.Cost)})
		if writeErr != nil {
			return outputStatus(stderr, "error:", writeErr)
		}
	} else {
		client.endLine()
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
