package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"charm.land/bubbles/v2/list"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	ada "github.com/miantiao-me/ada/src"
)

// The editor owns the draft. Only copy a selection back to it, never execute
// the selected command or send a message from the picker.
type choice struct{ label, value string }

func (c choice) FilterValue() string { return c.label }

type choiceRow struct{}

func (choiceRow) Height() int                         { return 1 }
func (choiceRow) Spacing() int                        { return 0 }
func (choiceRow) Update(tea.Msg, *list.Model) tea.Cmd { return nil }
func (choiceRow) Render(w io.Writer, m list.Model, i int, item list.Item) {
	text := ansi.Truncate(displayTabs(item.FilterValue(), 2), max(1, m.Width()-2), "…")
	if i == m.Index() {
		text = "› " + lipgloss.NewStyle().Bold(true).Reverse(true).Render(text)
	} else {
		text = "  " + text
	}
	io.WriteString(w, text)
}

func newPicker(rows []list.Item) list.Model {
	m := list.New(rows, choiceRow{}, 80, 20)
	m.SetShowTitle(false)
	m.SetShowFilter(false)
	m.SetShowPagination(false)
	m.SetShowStatusBar(false)
	m.SetShowHelp(false)
	return m
}

func commandChoices(ctx context.Context, k *ada.Kernel) []list.Item {
	var rows []list.Item
	for _, cmd := range k.AvailableCommands(ctx) {
		name := "/" + cmd.Name
		if plain(ansi.Strip(name)) != name || strings.ContainsAny(name, " \t\r\n") {
			continue
		}
		label := name + "  " + lineLabel(cmd.Description, 120)
		if cmd.ArgumentHint != "" {
			name += " "
		}
		rows = append(rows, choice{label, name})
	}
	return rows
}

func modelChoices(cfg ada.Config) []list.Item {
	var connected, other []list.Item
	for _, m := range ada.ModelChoices(cfg, "", false) {
		if plain(ansi.Strip(m.ID)) != m.ID || strings.ContainsAny(m.ID, " \t\r\n") {
			continue
		}
		row := choice{m.ID, "/model " + m.ID}
		if m.Connected {
			connected = append(connected, row)
		} else {
			row.label += "  " + lineLabel(m.CredentialStatus, 80)
			other = append(other, row)
		}
	}
	// An empty setup would otherwise offer only models that need a key.
	if len(connected) == 0 {
		for _, id := range ada.SubscriptionNames() {
			cmd := "/login " + id
			connected = append(connected, choice{cmd + "  Connect " + ada.SubscriptionLabel(id), cmd})
		}
	}
	return append(connected, other...)
}

func sessionChoices(k *ada.Kernel) ([]list.Item, error) {
	sessions, err := k.Store.Recent(k.CWD, 100)
	if err != nil {
		return nil, err
	}
	rows := make([]list.Item, 0, len(sessions))
	for _, s := range sessions {
		if plain(ansi.Strip(s.ID)) != s.ID || strings.ContainsAny(s.ID, " \t\r\n") {
			continue
		}
		title := strings.TrimSpace(lineLabel(s.Title, 100))
		if title == "" {
			title = ada.ShortID(s.ID)
		}
		when := time.Unix(0, s.LastActivity).Format("2006-01-02 15:04")
		label := fmt.Sprintf("%s  %s  %s", title, when, s.ID)
		rows = append(rows, choice{label, "/resume " + s.ID})
	}
	return rows, nil
}
