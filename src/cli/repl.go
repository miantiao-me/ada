package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/charmbracelet/colorprofile"
	"github.com/chzyer/readline"
	ada "github.com/miantiao-me/ada/src"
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
			if interactive && ctx.Err() == nil && isTerminal(in) {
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
		if prompt == "" && len(line.images) == 0 {
			continue
		}
		if commandPrefix(prompt) {
			command, arg := splitCommand(prompt)
			signIn := maySignIn(command, arg)
			if editor != nil && line.mixedCommand(ctx, k, command, arg) {
				if signIn {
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
			if editor != nil && !signIn {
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
				resumeSessionModel(cmdCtx, k, id)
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
					if signIn {
						editor.discardLoginInput(ctx)
					}
				case "/resume", "/new", "/fork", "/clone", "/rewind", "/model", "/mode", "/effort", "/fast":
					// A follow-up must not silently run against the previous session,
					// permissions or model when a requested change failed.
					editor.pauseQueue(ctx)
				}
			}
			if editor != nil && (previous != id || err == nil && (command == "/new" || command == "/rewind")) {
				// Paused submissions still need individual review after a switch.
				editor.draft.cut, editor.savedDraft = nil, nil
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
