package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	ada "github.com/miantiao-me/ada/src"
	"github.com/spf13/cobra"
)

const websiteURL = "https://ada.agi.li/"

// Cobra selects a handler before configuration and the session store are opened.
type commandSpec struct {
	run         func(management) error
	allowJSON   bool
	checkWrites bool
}

type options struct {
	commandSpec
	defaults                                *ada.Config
	interactive, inline                     bool
	steerStdin                              bool
	recover                                 bool
	command, subcommand                     string
	args                                    []string
	session                                 string
	prompt                                  string
	promptFile, help                        string
	all, refresh, live, deep, check         bool
	device, noFiles, force                  bool
	vs                                      []string
	scopes                                  string
	output                                  string
	db                                      string
	noSave, continuing, noPlugins, modelSet bool
	plugins, files, images                  []string
	model, effort, mode, sandbox            string
	fast, noNet                             bool
	workspaces, writeRoots                  []string
	task                                    ada.TaskOptions
	clean                                   ada.CleanOptions
}

func (o options) config(cwd string) (ada.Config, error) {
	c, err := ada.LoadCLIConfig(cwd)
	if err != nil {
		return c, err
	}
	c.Model = cmp.Or(o.model, c.Model)
	c.Effort = cmp.Or(o.effort, c.Effort)
	c.Sandbox = cmp.Or(o.sandbox, c.Sandbox)
	c.PermissionMode = cmp.Or(o.mode, c.PermissionMode)
	if o.fast {
		c.Fast = new(true)
	}
	c.Network = c.Network && !o.noNet
	c.Task = o.task.WithDefaults(c.Task)
	c.SkipProviderScripts = o.noPlugins
	for _, path := range o.workspaces {
		if path == "" {
			return c, errors.New("--workspace requires a directory")
		}
		absolute, err := ada.ResolvePath(cwd, path)
		if err != nil {
			return c, err
		}
		if info, err := os.Stat(absolute); err != nil || !info.IsDir() {
			return c, fmt.Errorf("invalid workspace %q", path)
		}
		c.WriteRoots = append(c.WriteRoots, absolute)
	}
	c.WriteRoots = append(c.WriteRoots, o.writeRoots...)
	return c, nil
}

func (o options) restoreSettings(k *ada.Kernel, id string) error {
	cfg := *o.defaults
	if err := k.Store.ResumeSettings(id, &cfg); err != nil {
		return err
	}
	// A restore command can predate a session's switch to read-only.
	if cfg.PermissionMode != "read-only" {
		cfg.PermissionMode = cmp.Or(o.mode, cfg.PermissionMode)
	}
	cfg.Effort = cmp.Or(o.effort, cfg.Effort)
	if o.fast {
		cfg.Fast = new(true)
	}
	k.Config = cfg
	k.SetLivePermissionMode(cfg.PermissionMode)
	return nil
}

func parse(args []string) (options, error) {
	var o options
	var help strings.Builder
	var inline, files, modes, formats []string
	var version, licenses, auto, yolo, readOnly, structured bool
	root := &cobra.Command{
		Use: "ada [flags] [--] [prompt]", Short: "Run a task or read a complete prompt from stdin",
		Long:    "Run a task or read a complete prompt from stdin.\n\nAda website and documentation: " + websiteURL,
		Example: "  ada \"Explain this project\"\n  git diff | ada --read-only --json \"Review this diff\"\n  ada -c \"Run the tests\"\n  ada -- help",
		Args:    cobra.ArbitraryArgs, SilenceErrors: true, SilenceUsage: true,
		Run: func(_ *cobra.Command, args []string) { o.args = args },
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetOut(&help)
	root.SetErr(&help)
	root.SetArgs(append([]string{}, args...))
	f := root.PersistentFlags()
	f.StringVarP(&o.session, "session", "s", "", "Resume a saved session in its workspace")
	f.BoolVarP(&o.continuing, "continue", "c", false, "Resume the latest session here")
	f.BoolVar(&o.noSave, "no-save", false, "Use an in-memory session store")
	f.StringVar(&o.db, "db", "", "Path to the session database")
	f.StringVarP(&o.model, "model", "m", "", "Use a provider/model (default "+ada.DefaultModel+")")
	f.StringVar(&o.effort, "effort", "", "Set reasoning effort (none|minimal|low|medium|high|xhigh|max)")
	f.BoolVar(&o.fast, "fast", false, "Use premium fast output on supported models")
	f.StringArrayVar(&modes, "mode", nil, "Set permission `mode` (ask|auto|yolo|read-only)")
	f.BoolVarP(&auto, "yes", "y", false, "Let a reviewer model approve or block risky calls")
	f.BoolVar(&yolo, "yolo", false, "Approve every call without review")
	f.BoolVar(&readOnly, "read-only", false, "Deny writes, shell and MCP")
	f.BoolVar(&o.noNet, "no-net", false, "Deny outbound network for shell and MCP children")
	f.StringVar(&o.sandbox, "sandbox", "", "Set sandbox mode (on|require|off)")
	f.StringArrayVar(&o.writeRoots, "write-root", nil, "Allow writes in an extra `directory` (repeatable)")
	f.StringArrayVar(&o.workspaces, "workspace", nil, "Add a writable workspace `directory` (repeatable)")
	f.StringArrayVar(&o.plugins, "plugin", nil, "Load a plugin `file` (repeatable)")
	f.BoolVar(&o.noPlugins, "no-plugins", false, "Skip external plugins")
	f.BoolVar(&structured, "json", false, "Print JSON for tasks and supported commands")
	f.StringArrayVar(&formats, "output-format", nil, "Output `format` (text|json|stream-json)")

	task := root.Flags()
	task.BoolVarP(&o.interactive, "interactive", "i", false, "Read prompts and slash commands one line at a time")
	task.BoolVarP(&version, "version", "v", false, "Show the Ada version")
	task.BoolVar(&licenses, "licenses", false, "List bundled licenses")
	task.StringArrayVarP(&inline, "print", "p", nil, "Run one `prompt` and print the answer")
	task.StringArrayVar(&files, "prompt-file", nil, "Read a prompt from a `file` or - for stdin")
	task.StringArrayVar(&o.files, "file", nil, "Attach a `file` (repeatable)")
	task.StringArrayVar(&o.images, "image", nil, "Attach an image `file` (repeatable)")
	task.BoolVar(&o.steerStdin, "steer-stdin", false, "Read guidance from stdin during -p")
	task.BoolVar(&o.recover, "recover", false, "Continue an interrupted session at a safe boundary")

	o.addCommands(root)
	cmd, err := root.ExecuteC()
	if err != nil {
		if cmd.HasParent() {
			return o, fmt.Errorf("%w\nusage: %s", err, cmd.UseLine())
		}
		return o, err
	}
	switch {
	case help.Len() > 0:
		o.command, o.help = "help", help.String()
		return o, nil
	case o.command == "login" && len(o.args) == 1 && o.args[0] == "help":
		o.command, o.help = "help", subscriptionUsageText
		return o, nil
	case version:
		o.command = "version"
		return o, nil
	case licenses:
		o.command = "licenses"
		return o, nil
	case o.command == "secret" && o.subcommand == "":
		return o, errors.New("usage: ada secret set <name> (value is read from stdin)")
	case o.command == "checkpoint" && o.subcommand == "":
		return o, errors.New("usage: ada checkpoint export <session> [file] | ada checkpoint import <file>")
	case o.command == "clean":
		if err := o.clean.Validate(); err != nil {
			return o, err
		}
	case o.command == "serve":
		addr, err := serveAddress(o.args)
		if err != nil {
			return o, err
		}
		o.args = []string{addr}
	}
	switch {
	case f.Changed("session") && o.session == "":
		return o, errors.New("--session needs an ID")
	case f.Changed("model") && o.model == "":
		return o, errors.New("--model needs a model ID")
	case f.Changed("db") && o.db == "":
		return o, errors.New("--db needs a path")
	case cmd.Flags().Changed("profile") && o.task.Profile == "":
		return o, errors.New("--profile needs a name")
	case cmd.Flags().Changed("schema") && len(o.task.Schema) == 0:
		return o, errors.New("--schema needs a JSON schema")
	case slices.Contains(o.files, ""):
		return o, errors.New("--file needs a path")
	case slices.Contains(o.images, ""):
		return o, errors.New("--image needs a path")
	case slices.Contains(o.plugins, ""):
		return o, errors.New("--plugin needs a path")
	case slices.Contains(o.writeRoots, ""):
		return o, errors.New("--write-root requires a directory")
	}
	o.modelSet = f.Changed("model") || os.Getenv("ADA_MODEL") != ""
	if f.Changed("effort") && !ada.ValidEffort(o.effort) {
		return o, errors.New("--effort must be none|minimal|low|medium|high|xhigh|max")
	}
	if f.Changed("sandbox") {
		o.sandbox = ada.ParseSandboxMode(o.sandbox)
		if o.sandbox == "" {
			return o, errors.New("--sandbox must be on|require|off")
		}
	}
	if cmd.Flags().Changed("budget-usd") && !(o.task.BudgetUSD > 0 && o.task.BudgetUSD < 1e15) {
		return o, errors.New("invalid cost budget")
	}
	if auto {
		modes = append(modes, "auto")
	}
	if yolo {
		modes = append(modes, "yolo")
	}
	if readOnly {
		modes = append(modes, "read-only")
	}
	for _, value := range modes {
		mode := ada.ParsePermissionMode(value)
		if mode == "" {
			return o, errors.New("--mode must be ask|auto|yolo|read-only")
		}
		if o.mode != "" && o.mode != mode {
			return o, fmt.Errorf("conflicting permission modes %q and %q", o.mode, mode)
		}
		o.mode = mode
	}
	if structured {
		formats = append(formats, "json")
	}
	for _, format := range formats {
		if format != "text" && format != "json" && format != "stream-json" {
			return o, errors.New("--output-format must be text, json or stream-json")
		}
		if o.output != "" && o.output != format {
			return o, errors.New("conflicting output formats")
		}
		o.output = format
	}
	o.output = cmp.Or(o.output, "text")
	if o.continuing && o.session != "" {
		return o, errors.New("cannot use both --session and --continue")
	}
	if o.steerStdin && len(inline) == 0 {
		return o, errors.New("--steer-stdin requires -p")
	}
	if !f.Changed("db") {
		o.db = ada.DefaultDB()
	}
	if o.noSave {
		switch {
		case o.continuing:
			return o, errors.New("--no-save cannot be used with --continue (-c)")
		case o.session != "":
			return o, errors.New("--no-save cannot be used with --session (-s)")
		case f.Changed("db"):
			return o, errors.New("--no-save cannot be used with --db")
		}
		o.db = ":memory:"
	}
	if cmd == root {
		err := o.setPrompt(root, inline, files)
		return o, err
	}
	if o.output != "text" {
		if o.output == "stream-json" {
			return o, errors.New("use --json for management commands")
		}
		if !o.allowJSON {
			if o.command == "mcp" {
				return o, errors.New("usage: ada mcp list [--json]")
			}
			return o, fmt.Errorf("%s does not support JSON output", o.command)
		}
		if o.command == "export" && len(o.args) > 1 && o.args[1] != "json" {
			return o, errors.New("conflicting output formats")
		}
	}
	return o, nil
}

func positiveInt(dst *int) func(string) error {
	return func(value string) error {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return errors.New("expected a positive integer")
		}
		*dst = n
		return nil
	}
}

func (o *options) taskFlags(cmd *cobra.Command) {
	task := cmd.Flags()
	task.StringVar(&o.task.Profile, "profile", "", "Use an agent profile")
	task.Func("schema", "Require an answer matching this JSON `schema`", func(s string) error {
		o.task.Schema = json.RawMessage(s)
		return nil
	})
	task.Func("max-tools", "Limit tool calls per task to `N`", positiveInt(&o.task.MaxTools))
	task.Func("max-steps", "Limit model steps per task to `N`", positiveInt(&o.task.MaxSteps))
	task.Func("token-budget", "Limit total tokens per task to `N`", positiveInt(&o.task.MaxTokens))
	task.Func("timeout-ms", "Set a deadline of `N` milliseconds", positiveInt(&o.task.TimeoutMS))
	task.Float64Var(&o.task.BudgetUSD, "budget-usd", 0, "Limit task cost in USD")
}

func (o *options) addCommands(root *cobra.Command) {
	root.AddGroup(
		&cobra.Group{ID: "tasks", Title: "Tasks"},
		&cobra.Group{ID: "sessions", Title: "Sessions"},
		&cobra.Group{ID: "providers", Title: "Models and accounts"},
		&cobra.Group{ID: "integrations", Title: "Extensions and integrations"},
		&cobra.Group{ID: "system", Title: "Diagnostics and updates"},
	)
	root.SetHelpCommandGroupID("system")
	group := "system"
	bind := func(cmd *cobra.Command, spec ...commandSpec) {
		cmd.Run = func(_ *cobra.Command, args []string) {
			if len(spec) > 0 {
				o.commandSpec = spec[0]
			}
			o.command, o.args = cmd.Name(), args
			if cmd.Parent() != root {
				o.command, o.subcommand = cmd.Parent().Name(), cmd.Name()
			}
		}
	}
	add := func(parent *cobra.Command, use, desc string, args cobra.PositionalArgs, spec ...commandSpec) *cobra.Command {
		cmd := &cobra.Command{Use: use, Short: desc, Args: args}
		bind(cmd, spec...)
		if parent == root {
			cmd.GroupID = group
		}
		parent.AddCommand(cmd)
		return cmd
	}
	add(root, "version", "Show the Ada version", cobra.NoArgs)
	group = "integrations"
	add(root, "trust [list|revoke]", "Manage trust for project plugins, MCP servers and allow rules", cobra.MaximumNArgs(1))
	serve := add(root, "serve [port|loopback:port]", "Serve ACP over HTTP and SSE (default "+defaultServeAddress+")", cobra.MaximumNArgs(1))
	acp := add(root, "acp", "Serve ACP over stdio", cobra.NoArgs)
	for _, cmd := range []*cobra.Command{root, acp, serve} {
		o.taskFlags(cmd)
	}
	group = "system"
	add(root, "update", "Update Ada or show the package manager command", cobra.NoArgs).Flags().BoolVar(&o.check, "check", false, "Only check for updates")
	group = "providers"
	secret := add(root, "secret", "Manage secrets", cobra.NoArgs)
	add(secret, "set <name>", "Store a secret from stdin", cobra.ExactArgs(1))
	login := add(root, "login [provider]", "Show saved sign-ins or sign in to a provider", cobra.MaximumNArgs(1))
	login.Flags().BoolVar(&o.device, "device", false, "Sign in from another device")
	login.SetHelpFunc(func(cmd *cobra.Command, _ []string) { cmd.Print(subscriptionUsageText) })
	// ACP v1 clients append terminal auth arguments to the agent command.
	add(acp, login.Use, login.Short, login.Args).Run = login.Run
	add(root, "logout [provider]", "List accounts or remove a named sign-in", cobra.MaximumNArgs(1))
	add(root, "usage [provider]", "Show usage, limits and balances", cobra.MaximumNArgs(1), commandSpec{allowJSON: true, checkWrites: true})
	models := add(root, "models [query]", "List available models", cobra.MaximumNArgs(1), commandSpec{allowJSON: true, checkWrites: true})
	models.Flags().BoolVar(&o.all, "all", false, "Include disconnected providers")
	models.Flags().BoolVar(&o.refresh, "refresh", false, "Refresh the model catalog")
	group = "system"
	doctor := add(root, "doctor [area ...]", "Check models, MCP, plugins, skills, sandbox, sessions and runtime", cobra.ArbitraryArgs, commandSpec{allowJSON: true, checkWrites: true})
	doctor.Flags().BoolVar(&o.deep, "deep", false, "Connect to servers and run plugins")

	group = "sessions"
	sessions := add(root, "sessions", "List recent conversations in this workspace", cobra.NoArgs, commandSpec{run: management.sessions, allowJSON: true, checkWrites: true})
	sessions.Flags().BoolVar(&o.live, "live", false, "Only show live sessions")
	sessions.Flags().BoolVar(&o.all, "all", false, "Include every workspace")
	clean := add(root, "clean", "Preview or delete old conversations in this workspace", cobra.NoArgs, commandSpec{run: management.cleanSessions, allowJSON: true, checkWrites: true})
	clean.Flags().Func("days", "Select conversations inactive for more than `N` days", positiveInt(&o.clean.Days))
	clean.Flags().Func("keep", "Keep the `N` most recent conversations", positiveInt(&o.clean.Keep))
	clean.Flags().BoolVar(&o.all, "all", false, "Include every workspace")
	clean.Flags().BoolVar(&o.clean.Confirm, "delete", false, "Delete the selected conversations")
	clean.MarkFlagsMutuallyExclusive("days", "keep")
	add(root, "waits", "Show tasks waiting for time or input", cobra.NoArgs, commandSpec{run: management.waits, allowJSON: true, checkWrites: true}).GroupID = "tasks"
	log := add(root, "log [session]", "Show a session's event tree", cobra.MaximumNArgs(1), commandSpec{run: management.log, allowJSON: true, checkWrites: true})
	log.Flags().BoolVar(&o.all, "all", false, "Use the latest session across workspaces")
	add(root, "fork <session> [event]", "Copy a conversation up to an event", cobra.RangeArgs(1, 2), commandSpec{run: management.branch, checkWrites: true})
	add(root, "clone <session>", "Copy all conversation branches", cobra.ExactArgs(1), commandSpec{run: management.branch, checkWrites: true})
	add(root, "export <session> [markdown|json|html]", "Export a conversation", cobra.RangeArgs(1, 2), commandSpec{run: management.export, allowJSON: true, checkWrites: true})
	rewind := o.rewindCommand()
	rewind.GroupID = group
	bind(rewind, commandSpec{checkWrites: true})
	root.AddCommand(rewind)
	checkpoint := add(root, "checkpoint", "Save or restore a complete session", cobra.NoArgs)
	add(checkpoint, "export <session> [file]", "Save a session", cobra.RangeArgs(1, 2), commandSpec{run: management.saveCheckpoint, checkWrites: true})
	add(checkpoint, "import <file>", "Restore a saved session", cobra.ExactArgs(1), commandSpec{run: management.restoreCheckpoint, checkWrites: true})
	replay := add(root, "replay <session>", "Replay a recorded session against other plugins", cobra.ExactArgs(1), commandSpec{checkWrites: true})
	replay.GroupID = "tasks"
	replay.Flags().StringArrayVar(&o.vs, "vs", nil, "Compare with a plugin `file` (repeatable)")
	replay.Flags().BoolVar(&o.deep, "deep", false, "Replay sub-agents too")

	group = "integrations"
	mcpList := commandSpec{run: management.mcpList, allowJSON: true}
	mcp := add(root, "mcp", "Manage MCP servers and resources", cobra.NoArgs, mcpList)
	add(mcp, "list", "List servers", cobra.NoArgs, mcpList)
	add(mcp, "logout <server>", "Forget OAuth tokens", cobra.ExactArgs(1))
	add(mcp, "resources [server]", "List resources", cobra.MaximumNArgs(1))
	add(mcp, "read <server> <uri>", "Read a resource", cobra.ExactArgs(2))
	add(mcp, "prompts", "List prompts", cobra.NoArgs)
	add(mcp, "prompt <server> <name> [arg=value ...]", "Expand a prompt", cobra.MatchAll(cobra.MinimumNArgs(2), func(_ *cobra.Command, args []string) error {
		for _, arg := range args[2:] {
			if name, _, ok := strings.Cut(arg, "="); !ok || name == "" {
				return errors.New("expected a named argument (arg=value)")
			}
		}
		return nil
	}))
	mcpLogin := add(mcp, "login <server>", "Authorize an HTTP server", cobra.ExactArgs(1))
	mcpLogin.Long = "Authorize an HTTP server in a browser. Set ADA_NO_BROWSER=1 to print the URL instead."
	mcpLogin.Flags().StringVar(&o.scopes, "scope", "", "Space-separated OAuth scopes")
	add(mcp, "help", "Show MCP commands", cobra.NoArgs).Run = func(*cobra.Command, []string) { _ = mcp.Help() }
}

func (o *options) rewindCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "rewind <event>", Short: "Return to an earlier event and restore files", Args: cobra.ExactArgs(1)}
	cmd.Flags().BoolVar(&o.noFiles, "no-files", false, "Leave files unchanged")
	cmd.Flags().BoolVar(&o.force, "force", false, "Overwrite conflicting changes")
	return cmd
}

func (o *options) setPrompt(cmd *cobra.Command, inline, files []string) error {
	switch {
	case o.interactive && (o.recover || o.output != "text" || len(o.args)+len(inline)+len(files)+len(o.files)+len(o.images) != 0):
		return errors.New("--interactive cannot be combined with one-shot input or structured output")
	case o.recover && o.session == "" && !o.continuing,
		o.recover && (len(o.args)+len(inline)+len(files)+len(o.files)+len(o.images) != 0):
		return errors.New("--recover requires a saved session without new input")
	case len(inline) > 0 && len(files) > 0:
		return errors.New("cannot use both -p and --prompt-file")
	case len(inline) > 1 || len(files) > 1:
		return errors.New("provide only one prompt")
	case len(inline) > 0:
		if len(o.args) != 0 {
			return errors.New("cannot combine -p with positional arguments")
		}
		o.prompt, o.inline = inline[0], true
	case len(files) > 0:
		if len(o.args) != 0 {
			return errors.New("cannot combine --prompt-file with positional arguments")
		}
		if files[0] == "" {
			return errors.New("--prompt-file needs a path")
		}
		o.promptFile = files[0]
	case len(o.args) > 0:
		if len(o.args) == 1 && cmd.ArgsLenAtDash() != 0 {
			if name := suggestedCommand(cmd, o.args[0]); name != "" {
				return fmt.Errorf("unknown command %q, did you mean %q? Use -p for a literal prompt", o.args[0], name)
			}
		}
		o.prompt = strings.Join(o.args, " ")
	case cmd.ArgsLenAtDash() == 0:
		return errors.New("use ada -- <prompt> for a literal prompt")
	default:
		return nil
	}
	if o.promptFile == "" && strings.Trim(o.prompt, terminalWhitespace) == "" {
		return errors.New("prompt is empty")
	}
	return nil
}

// A positional argument can be prose. Keep Cobra's suggestions to close matches.
func suggestedCommand(root *cobra.Command, word string) string {
	if len(word) < 4 || len(word) > len("checkpoint")+1 || strings.ContainsAny(word, " \t\n") {
		return ""
	}
	root.SuggestionsMinimumDistance = 1
	for _, name := range root.SuggestionsFor(word) {
		if len(name) >= 3 && len(name) <= len(word)+1 {
			return name
		}
	}
	if len(word) >= 5 {
		root.SuggestionsMinimumDistance = 2
		for _, name := range root.SuggestionsFor(word) {
			if len(name) == len(word) && (word[:2] == name[:2] || word[len(word)-2:] == name[len(name)-2:]) {
				return name
			}
		}
	}
	return ""
}
