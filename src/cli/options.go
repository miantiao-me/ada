package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	ada "github.com/miantiao-me/ada/src"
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

type promptSource uint8

const (
	inlinePrompt promptSource = 1 << iota
	filePrompt
)

type options struct {
	steerStdin                              bool
	recover                                 bool
	command                                 string
	args                                    []string
	session                                 string
	prompt                                  string
	source                                  promptSource
	output                                  string
	db                                      string
	noSave, continuing, noPlugins, modelSet bool
	plugins, files, images                  []string
}

func parse(args []string, c *ada.Config) (options, error) {
	var task ada.TaskOptions
	var sessionSet, dbSet bool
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
			o.source |= inlinePrompt
			o.prompt = value()
		case "--prompt-file":
			o.source |= filePrompt
			o.prompt = value()
		case "--output-format":
			o.output = value()
			if err == nil && o.output != "text" && o.output != "json" && o.output != "stream-json" {
				return o, errors.New("--output-format must be text, json or stream-json")
			}
		case "-s", "--session":
			o.session, sessionSet = value(), true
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
			o.db, dbSet = value(), true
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
			if o.command == "" && o.source == 0 && !strings.HasPrefix(arg, "-") {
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
	if o.steerStdin && o.source&inlinePrompt == 0 {
		return o, errors.New("--steer-stdin requires -p")
	}
	if o.noSave {
		if o.continuing {
			return o, errors.New("--no-save cannot be used with --continue (-c)")
		}
		if sessionSet {
			return o, errors.New("--no-save cannot be used with --session (-s)")
		}
		if dbSet {
			return o, errors.New("--no-save cannot be used with --db")
		}
		o.db = ":memory:"
	}
	switch o.source {
	case inlinePrompt | filePrompt:
		return o, errors.New("cannot use both -p and --prompt-file")
	case inlinePrompt:
		if strings.Trim(o.prompt, terminalWhitespace) == "" {
			return o, errors.New("prompt is empty")
		}
	case filePrompt:
		if o.command != "" || len(o.args) > 0 {
			return o, errors.New("cannot combine --prompt-file with positional arguments")
		}
		if o.prompt == "" {
			return o, errors.New("--prompt-file needs a path")
		}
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
		o.source = inlinePrompt
		o.prompt = strings.Join(append([]string{o.command}, o.args...), " ")
		o.command = ""
		o.args = nil
	}
	return o, nil
}
