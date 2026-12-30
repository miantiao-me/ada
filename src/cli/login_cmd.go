package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	ada "github.com/miantiao-me/ada/src"
	"golang.org/x/term"
)

var subscriptionOptions = strings.Join(ada.SubscriptionNames(), "|")
var subscriptionChoices = strings.Join(ada.SubscriptionNames(), " or ")
var subscriptionUsageText = func() string {
	var b strings.Builder
	b.WriteString("usage:\n")
	for _, id := range ada.SubscriptionNames() {
		if ada.IsGatewayLogin(id) {
			fmt.Fprintf(&b, "  ada login %-18s connect with a base URL and API token\n", id)
			continue
		}
		fmt.Fprintf(&b, "  ada login %s [--device]   sign in with a %s plan\n", id, ada.SubscriptionPlans(id))
	}
	fmt.Fprintf(&b, `  ada login                     show saved sign-ins
  ada logout                    list saved sign-ins and keys
  ada logout <provider>         remove a named sign-in or key
  ada usage [%s] [--json] show usage and available balances

Subscription sign-in opens a browser. ADA_NO_BROWSER=1 only prints the URL.
Use --device for subscriptions on a remote machine to enter a code on another device.
`, subscriptionOptions)
	return b.String()
}()

type subscriptionArgumentError string

func (e subscriptionArgumentError) Error() string { return string(e) }

var replLoginUsage = "usage: /login " + subscriptionOptions

func replLoginProvider(cfg ada.Config, arg string) string {
	if arg == "" {
		arg, _ = ada.SplitModel(cfg.Model)
	}
	if cfg.ExternalProvider(arg) {
		return arg
	}
	return ada.SubscriptionID(arg)
}

func signInError(provider string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return fmt.Errorf("%s sign-in failed: %s", ada.SubscriptionLabel(provider), plain(ada.Redact(err.Error())))
}

type loginInput struct {
	file    *os.File
	scan    *bufio.Scanner
	editor  *lineEditor
	prompts io.Writer
}

// A login prompt can inherit a paste split across the editor's keyboard wake.
// x/term writes the prompt before its first Read, even for a lone ESC.
type loginKeyboard struct {
	ctx context.Context
	*lineEditor
}

func (k loginKeyboard) Read(buf []byte) (int, error) {
	if k.loginPrefix != "" {
		k.finishLoginPaste(k.ctx, "")
	}
	for k.input == "" {
		if !k.readBatch(k.ctx) {
			return 0, cmp.Or(k.ctx.Err(), io.EOF)
		}
	}
	n := copy(buf, k.input)
	k.input = k.input[n:]
	return n, nil
}

type rawLoginTerminal struct {
	io.Reader
	io.Writer
}

func (t rawLoginTerminal) Read(buf []byte) (int, error) {
	n, err := t.Reader.Read(buf)
	// In raw mode Ctrl+C is a byte. x/term otherwise reports it as EOF, like Ctrl+D.
	if bytes.IndexByte(buf[:n], '\x03') >= 0 {
		return 0, context.Canceled
	}
	return n, err
}

func (in loginInput) read(ctx context.Context, out io.Writer, prompt string, secret bool) (string, error) {
	scan := func(s *bufio.Scanner) (string, error) {
		fmt.Fprint(out, prompt)
		if !s.Scan() {
			return "", cmp.Or(s.Err(), io.EOF)
		}
		return s.Text(), nil
	}
	if !isTerminal(in.file) {
		return scan(in.scan)
	}

	var reader io.Reader
	var err error
	raw := secret || runtime.GOOS == "windows"
	if e := in.editor; e != nil && e.state != nil {
		raw = true
		reader = loginKeyboard{ctx, e}
		defer func() {
			e.close()
			e.input = ""
		}()
	} else {
		if secret {
			// Disable echo before advertising the prompt. ReadPassword(fd) would
			// block on the descriptor even after the context was cancelled.
			fd := int(in.file.Fd())
			state, err := term.MakeRaw(fd)
			if err != nil {
				return "", err
			}
			defer term.Restore(fd, state)
		}
		var release func()
		reader, release, err = interruptibleReader(ctx, in.file)
		if err != nil {
			return "", err
		}
		defer release()
	}

	var value string
	if raw {
		// The Windows cancel reader also puts ordinary prompts in raw mode.
		tty := term.NewTerminal(rawLoginTerminal{reader, out}, prompt)
		if secret {
			value, err = tty.ReadPassword(prompt)
		} else {
			value, err = tty.ReadLine()
		}
	} else {
		value, err = scan(bufio.NewScanner(reader))
	}
	if err = cmp.Or(ctx.Err(), err); err != nil {
		fmt.Fprint(out, "\r\n")
		return "", err
	}
	return value, nil
}

func (in loginInput) gateway(ctx context.Context, cfg ada.Config, provider string, out io.Writer) error {
	if in.file == nil {
		return io.ErrUnexpectedEOF
	}
	// A piped REPL shares its scanner with later commands. Standalone login
	// also needs to interrupt a pipe that has not delivered a complete line.
	if in.scan == nil && !isTerminal(in.file) {
		var source io.Reader = in.file
		info, err := in.file.Stat()
		if err != nil {
			return err
		}
		// The Windows cancel reader opens CONIN$ and cannot read a pipe.
		if runtime.GOOS != "windows" && info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
			reader, release, err := interruptibleReader(ctx, in.file)
			if err != nil {
				return err
			}
			defer release()
			source = reader
		}
		in.scan = bufio.NewScanner(source)
	}
	base, token := cfg.GatewayDefaults(provider)
	read := func(label, fallback string, secret bool) (string, error) {
		hint := fallback
		if secret && hint != "" {
			hint = "Enter for default"
		}
		value, err := in.read(ctx, cmp.Or(in.prompts, out), fmt.Sprintf("%s [%s]: ", label, hint), secret)
		if err == io.EOF {
			return "", errors.New("login cancelled")
		}
		if err != nil {
			return "", err
		}
		return cmp.Or(strings.TrimSpace(value), fallback), nil
	}
	if cfg.ExternalProvider(provider) {
		token, err := read("API Token", "", true)
		if err != nil {
			return err
		}
		return cfg.ProviderAccount(ctx, provider, "login", token, out)
	}
	base, err := read("Base URL", base, false)
	if err != nil {
		return err
	}
	token, err = read("API Token", token, true)
	if err != nil {
		return err
	}
	return ada.SignInGateway(ctx, cfg, provider, base, token, out)
}

func (in loginInput) chooseModel(ctx context.Context, k *ada.Kernel, name string, out io.Writer) error {
	if !isTerminal(in.file) || k.Config.CheckModelAccess() == nil {
		return nil
	}
	provider := cmp.Or(ada.SubscriptionID(name), name)
	var choices []string
	for _, m := range ada.ModelChoices(k.Config, provider+"/", true) {
		if m.Provider == provider && m.Connected {
			choices = append(choices, m.ID)
		}
	}
	if len(choices) == 0 {
		return nil
	}
	prompts := cmp.Or(in.prompts, out)
	fmt.Fprintf(prompts, "Choose a default model (%s is unavailable)\n", plain(k.Config.Model))
	for i, id := range choices {
		fmt.Fprintf(prompts, "  %d. %s\n", i+1, plain(id))
	}
	for {
		value, err := in.read(ctx, prompts, "Save globally [number or Enter to skip]: ", false)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return nil
		}
		n, err := strconv.Atoi(value)
		if err == nil && n >= 1 && n <= len(choices) {
			return in.lineSetting(ctx, k, "model", choices[n-1], "--global", out)
		}
	}
}

func replSubscription(ctx context.Context, cfg ada.Config, cmd, arg string, out io.Writer) error {
	if cmd == "logout" {
		return subscriptionCommand(ctx, cfg, options{command: cmd, args: strings.Fields(arg)}, out, loginInput{})
	}
	current, _ := ada.SplitModel(cfg.Model)
	if provider := cmp.Or(arg, current); cfg.ExternalProvider(provider) {
		return cfg.ProviderAccount(ctx, provider, cmd, "", out)
	}
	provider := ada.SubscriptionID(arg)
	if arg != "" && provider == "" {
		return subscriptionArgumentError("usage: /usage [" + subscriptionOptions + "]")
	}
	return ada.PrintSubscriptionUsage(ctx, cfg, provider, false, bestEffortOutput{out})
}

func subscriptionCommand(ctx context.Context, cfg ada.Config, opt options, out io.Writer, in loginInput) error {
	cmd, device, raw := opt.command, opt.device, opt.output == "json"
	var provider string
	if cmd == "logout" && len(opt.args) == 0 {
		ada.SubscriptionStatus(out)
		for _, name := range cfg.StoredProviderKeys() {
			fmt.Fprintf(out, "%s  stored API key\n", plain(name))
		}
		return nil
	}
	if len(opt.args) > 0 {
		arg := opt.args[0]
		subscription := ada.SubscriptionID(arg)
		switch {
		case cfg.ExternalProvider(arg):
			provider = arg
		case subscription != "":
			provider = subscription
		case cmd == "logout":
			if _, known := ada.ProviderStatus(cfg, arg); !known {
				return subscriptionArgumentError(fmt.Sprintf("unknown provider %q", arg))
			}
			path, removed, err := cfg.DeleteStoredProviderKey(arg)
			if err != nil {
				return err
			}
			if !removed {
				fmt.Fprintf(out, "no stored %s key (keys from environment variables or config stay)\n", plain(arg))
				return nil
			}
			fmt.Fprintf(out, "removed the %s key from %s\n", plain(arg), cmp.Or(path, "the OS keychain"))
			return nil
		case cmd == "usage":
			return subscriptionArgumentError(strings.TrimRight(subscriptionUsageText, "\n"))
		default:
			return subscriptionArgumentError(fmt.Sprintf("ada %s: unknown subscription %q (%s)", cmd, arg, subscriptionChoices))
		}
	}
	if cfg.ExternalProvider(provider) && cmd != "login" {
		return cfg.ProviderAccount(ctx, provider, cmd, "", out)
	}
	switch cmd {
	case "login":
		if ada.IsGatewayLogin(provider) || cfg.ExternalProvider(provider) {
			if device {
				return subscriptionArgumentError("ada login: --device is unavailable for " + provider)
			}
			return signInError(provider, in.gateway(ctx, cfg, provider, out))
		}
		if device {
			if provider == "" {
				return subscriptionArgumentError("ada login: --device requires a subscription (" + subscriptionChoices + ")")
			}
			return signInError(provider, ada.SignInDevice(ctx, cfg, provider, out))
		}
		if provider == "" {
			ada.SubscriptionStatus(out)
			return nil
		}
		return signInError(provider, ada.SignIn(ctx, cfg, provider, out))
	case "logout":
		if err := ada.SignOut(ctx, provider); err != nil {
			return err
		}
		fmt.Fprintln(out, "signed out of", ada.SubscriptionLabel(provider))
	case "usage":
		// The standalone command defaults to a saved sign-in. /usage passes its provider explicitly.
		cfg.Model = ""
		return ada.PrintSubscriptionUsage(ctx, cfg, provider, raw, bestEffortOutput{out})
	}
	return nil
}
