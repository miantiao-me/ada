package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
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

func replLoginProvider(model, arg string) string {
	if arg == "" {
		arg, _ = ada.SplitModel(model)
	}
	return ada.SubscriptionID(arg)
}

func signInError(provider string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s sign-in failed: %s", ada.SubscriptionLabel(provider), plain(ada.Redact(err.Error())))
}

type loginInput struct {
	file   *os.File
	scan   *bufio.Scanner
	editor *lineEditor
}

func (in loginInput) gateway(ctx context.Context, cfg ada.Config, provider string, out io.Writer) error {
	if in.file == nil {
		return io.ErrUnexpectedEOF
	}
	if in.scan == nil {
		in.scan = bufio.NewScanner(in.file)
	}
	base, token := cfg.GatewayDefaults(provider)
	read := func(label, fallback string, secret bool) (string, error) {
		fmt.Fprintf(out, "%s [%s]: ", label, fallback)
		var value string
		if secret && term.IsTerminal(int(in.file.Fd())) {
			data, err := term.ReadPassword(int(in.file.Fd()))
			fmt.Fprintln(out)
			if err != nil {
				return "", err
			}
			value = string(data)
		} else {
			if !in.scan.Scan() {
				return "", errors.New("login cancelled")
			}
			value = in.scan.Text()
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
	if in.file == nil || !term.IsTerminal(int(in.file.Fd())) || k.Config.CheckModelAccess() == nil {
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
	if in.scan == nil {
		in.scan = bufio.NewScanner(in.file)
	}
	fmt.Fprintf(out, "Choose a default model (%s is unavailable)\n", plain(k.Config.Model))
	for i, id := range choices {
		fmt.Fprintf(out, "  %d. %s\n", i+1, plain(id))
	}
	for {
		fmt.Fprint(out, "Save globally [number or Enter to skip]: ")
		if !in.scan.Scan() {
			return nil
		}
		value := strings.TrimSpace(in.scan.Text())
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
	if cfg.ExternalProvider(cmp.Or(arg, current)) {
		return cfg.ProviderAccount(ctx, cmp.Or(arg, current), cmd, "", out)
	}
	switch cmd {
	case "usage":
		if arg == "" {
			return ada.PrintSubscriptionUsage(ctx, cfg, "", false, bestEffortOutput{out})
		}
		if ada.SubscriptionID(arg) == "" {
			return subscriptionArgumentError("usage: /usage [" + subscriptionOptions + "]")
		}
		return subscriptionCommand(ctx, cfg, options{command: cmd, args: []string{arg}}, out, loginInput{})
	}
	return nil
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
		switch {
		case arg == "help" && cmd == "login":
			io.WriteString(out, subscriptionUsageText)
			return nil
		case cfg.ExternalProvider(arg):
			provider = arg
		case ada.SubscriptionID(arg) != "":
			provider = ada.SubscriptionID(arg)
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
