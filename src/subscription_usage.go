package ada

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/miantiao-me/ada/src/wire"
)

func (c Config) usageProvider(name string) string {
	if name != "" {
		return name
	}
	provider, _ := SplitModel(c.Model)
	if _, ok := subscriptions[provider]; ok {
		return provider
	}
	for _, candidate := range subscriptionNames {
		if c.checkProviderPlugin(candidate) != nil {
			continue
		}
		if _, err := c.env.loadLogin(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func subscriptionUsage(ctx context.Context, c Config, name string) (wire.Object, Login, error) {
	if name == "" {
		return nil, Login{}, fmt.Errorf("not signed in (`ada login %s`)", strings.Join(subscriptionNames, "` or `ada login "))
	}
	sub, ok := subscriptions[name]
	if !ok {
		return nil, Login{}, fmt.Errorf("usage is unavailable for %s", name)
	}
	if err := c.checkProviderPlugin(name); err != nil {
		return nil, Login{}, err
	}
	if p := c.Providers[name]; sub.Gateway == nil && p.repositoryConfig && p.BaseURL != "" && strings.TrimRight(p.BaseURL, "/") != providers[name].BaseURL {
		return nil, Login{}, errors.New("configure the subscription gateway in your user settings to check usage")
	}
	login, err := c.env.subscriptionToken(ctx, name, "")
	if err != nil {
		return nil, Login{}, loginError(name, err)
	}
	if sub.Gateway != nil {
		report, err := c.env.gatewayUsage(ctx, name, login, false)
		return report, login, err
	}
	base := strings.TrimSuffix(providerConfig(c, name).BaseURL, sub.TrimBase)
	return c.env.subscriptionGet(ctx, name, base+sub.Usage, true, login)
}

func PrintSubscriptionUsage(ctx context.Context, c Config, name string, raw bool, out io.Writer) error {
	name = c.usageProvider(name)
	usage, login, err := subscriptionUsage(ctx, c, name)
	if err != nil {
		return err
	}
	if raw {
		encoder := json.NewEncoder(out)
		encoder.SetEscapeHTML(false)
		return encoder.Encode(usage)
	}
	return writeAccountUsage(name, login, usage, out)
}

func writeAccountUsage(name string, login Login, usage wire.Object, out io.Writer) error {
	sub := subscriptions[name]
	result, err := sub.Call("usage", wire.JSON(usage))
	if err != nil {
		return err
	}
	var report struct {
		Lines   []string
		Plan    *string
		Windows []struct {
			Label, End string
			Seconds    int
			Used       json.Number
			Reset      *int
		}
		Reached bool
		Credits string
	}
	if err := json.Unmarshal([]byte(result), &report); err != nil {
		return err
	}
	if len(report.Lines) == 0 && len(report.Windows) == 0 && report.Credits == "" && report.Plan == nil && !report.Reached {
		return fmt.Errorf("%s returned no usable usage information", sub.Label)
	}
	title := sub.Label
	if report.Plan != nil || login.Plan != "" {
		plan := login.Plan
		if report.Plan != nil {
			plan = *report.Plan
		}
		title += " " + firstLine(plan, 100) + " plan"
	}
	if login.Email != "" {
		title += " · " + firstLine(login.Email, 256)
	}
	fmt.Fprintln(out, title)
	for _, line := range report.Lines {
		line = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, firstLine(line, 1024))
		fmt.Fprintln(out, "  "+line)
	}
	for _, window := range report.Windows {
		label := window.Label
		if window.Seconds > 0 {
			label = humanSpan(window.Seconds)
		}
		fmt.Fprintf(out, "  %-8s %3s%% used", label, window.Used)
		if window.Reset != nil {
			fmt.Fprint(out, " · resets in ", humanSpan(*window.Reset))
		} else if t, err := time.Parse(time.RFC3339, window.End); err == nil {
			fmt.Fprint(out, " · resets at ", t.UTC().Format(time.RFC3339))
		}
		fmt.Fprintln(out)
	}
	if report.Reached {
		fmt.Fprintln(out, "  the limit is reached")
	}
	if report.Credits != "" {
		fmt.Fprintln(out, "  credits ", report.Credits)
	}
	return nil
}

func humanSpan(seconds int) string {
	seconds = max(0, seconds)
	days, hours, minutes := seconds/86400, seconds%86400/3600, seconds%3600/60
	switch {
	case days > 0 && hours > 0:
		return fmt.Sprintf("%dd%dh", days, hours)
	case days > 0:
		return fmt.Sprintf("%dd", days)
	case hours > 0 && minutes > 0:
		return fmt.Sprintf("%dh%dm", hours, minutes)
	case hours > 0:
		return fmt.Sprintf("%dh", hours)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
