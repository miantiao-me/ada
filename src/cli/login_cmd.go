package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	ada "github.com/miantiao-me/ada/src"
)

const subscriptionUsageText = `usage:
  ada login codex [--device] sign in with a ChatGPT plan (Plus, Pro, Business, Enterprise, Edu)
  ada login grok [--device]  sign in with a SuperGrok or X Premium plan
  ada login                  show which subscriptions are signed in
  ada logout <codex|grok>    sign out and revoke the stored tokens
  ada usage [codex] [--json] show the plan's usage limits

A browser opens to sign in (ADA_NO_BROWSER=1 only prints the URL). Pass --device on
headless or remote machines to print a code to enter on another device instead of
using a loopback redirect. The tokens are stored in the OS keychain; models are then
available as codex/<model> and grok/<model>.
`

type subscriptionArgumentError string

func (e subscriptionArgumentError) Error() string { return string(e) }

const replLoginUsage = "usage: /login codex|grok  (ChatGPT or SuperGrok / X Premium subscription)"

func subscriptionID(name string) string {
	switch name {
	case "codex", "chatgpt":
		return "codex"
	case "grok", "supergrok":
		return "grok"
	default:
		return ""
	}
}

func replLoginProvider(model, arg string) string {
	if arg == "" {
		arg, _ = ada.SplitModel(model)
	}
	return subscriptionID(arg)
}

func signInError(provider string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s sign-in failed: %s", ada.SubscriptionLabel(provider), plain(ada.Redact(err.Error())))
}

func replSignIn(ctx context.Context, k *ada.Kernel, cfg ada.Config, provider string, out io.Writer, notice func(string)) {
	finish := k.BeginNotificationWork()
	defer finish()
	if err := signInError(provider, ada.SignInInteractive(ctx, cfg, provider, out, notice)); err != nil {
		notice(err.Error())
	}
}

func replSubscription(ctx context.Context, cfg ada.Config, cmd, arg string, out io.Writer) error {
	current, _ := ada.SplitModel(cfg.Model)
	switch cmd {
	case "usage":
		provider := subscriptionID(arg)
		if provider == "" {
			provider = subscriptionID(current)
		}
		if provider == "" {
			provider = "codex"
		}
		return subscriptionCommand(ctx, cfg, cmd, []string{provider}, out)
	case "logout":
		id := current
		if arg != "" {
			id = arg
		}
		if provider := subscriptionID(id); provider != "" {
			return subscriptionCommand(ctx, cfg, cmd, []string{provider}, out)
		}
		path, removed, err := cfg.DeleteStoredProviderKey(id)
		if err != nil {
			return err
		}
		if !removed {
			fmt.Fprintf(out, "no stored %s key (keys from environment variables or config stay)\n", plain(id))
			return nil
		}
		store := path
		if store == "" {
			store = "the OS keychain"
		}
		fmt.Fprintf(out, "removed the %s key from %s\n", plain(id), store)
	}
	return nil
}

func subscriptionCommand(ctx context.Context, cfg ada.Config, cmd string, args []string, out io.Writer) error {
	var provider string
	var device, raw bool
	if cmd == "logout" && len(args) != 1 {
		return subscriptionArgumentError(strings.TrimRight(subscriptionUsageText, "\n"))
	}
	for _, arg := range args {
		switch {
		case arg == "help" || arg == "--help" || arg == "-h":
			if cmd == "login" {
				io.WriteString(out, subscriptionUsageText)
				return nil
			}
			return subscriptionArgumentError(strings.TrimRight(subscriptionUsageText, "\n"))
		case cmd == "login" && arg == "--device":
			device = true
		case cmd == "usage" && arg == "--json":
			raw = true
		case subscriptionID(arg) != "":
			provider = subscriptionID(arg)
		default:
			if cmd == "usage" {
				return subscriptionArgumentError(strings.TrimRight(subscriptionUsageText, "\n"))
			}
			return subscriptionArgumentError(fmt.Sprintf("ada %s: unknown subscription %q (codex or grok)", cmd, arg))
		}
	}
	switch cmd {
	case "login":
		if device {
			if provider == "" {
				return subscriptionArgumentError("ada login: --device requires a subscription (codex or grok)")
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
