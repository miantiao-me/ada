package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	ada "github.com/miantiao-me/ada/src"
)

func listSessions(store *ada.Store, out, stderr io.Writer) error {
	rows, err := store.List("", "", 30)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(stderr, "no sessions yet")
	}
	for _, s := range rows {
		title, _, _ := strings.Cut(s.Title, "\n")
		if len(title) > 40 {
			end := 40
			for end > 0 && !utf8.RuneStart(title[end]) {
				end--
			}
			title = title[:end]
		}
		fmt.Fprintf(out, "%s  %s  %+4d events  %s%s  %s\n", s.ID, formatDate(s.Created), s.Events, title, strings.Repeat(" ", 40-len(title)), s.CWD)
	}
	return nil
}

func formatDate(ns int64) string {
	return time.Unix(0, max(0, ns)).UTC().Format("2006-01-02")
}

func resolveSession(store *ada.Store, id string) (ada.Session, error) {
	if id != "" {
		s, err := store.Session(id)
		if errors.Is(err, ada.ErrNotFound) {
			return ada.Session{}, errors.New("no such session")
		}
		return s, err
	}
	rows, err := store.List("", "", 1)
	if err != nil {
		return ada.Session{}, err
	}
	if len(rows) == 0 {
		return ada.Session{}, errors.New("no such session")
	}
	return rows[0], nil
}

func printTree(store *ada.Store, id string, out io.Writer) error {
	s, err := resolveSession(store, id)
	if err != nil {
		return err
	}
	tree, err := store.Tree(s)
	if err == nil {
		fmt.Fprint(out, tree)
	}
	return err
}

func listModels(ctx context.Context, cfg ada.Config, args []string, out, stderr io.Writer) int {
	query := ""
	var all, refresh bool
	for _, arg := range args {
		switch arg {
		case "--all":
			all = true
		case "--refresh":
			refresh = true
		default:
			query = arg
		}
	}
	if !refresh {
		cfg = cfg.WithModelCatalog()
	}
	provider, _, _ := strings.Cut(ada.ASCIILower(query), "/")
	var refreshedAccount bool
	if refresh && (provider == "codex" || provider == "grok") {
		var err error
		refreshedAccount, err = ada.RefreshSignedInModels(ctx, cfg.WithModelCatalog(), provider)
		if ctx.Err() == context.Canceled {
			return 130
		}
		if err != nil {
			fmt.Fprintln(stderr, "ada: could not refresh the "+provider+" model list:", ada.Redact(err.Error()))
			return 1
		}
	}
	if !refreshedAccount && (refresh || !cfg.HasModelCatalog()) {
		err := ada.RefreshModels(ctx)
		if ctx.Err() == context.Canceled {
			return 130
		}
		if err != nil {
			fmt.Fprintln(stderr, "ada: could not refresh the model registry:", ada.Redact(err.Error()))
			if refresh {
				return 1
			}
		} else if refresh {
			fmt.Fprintln(stderr, "refreshed the model catalog →", ada.ModelCatalogPath())
		}
	}
	if refresh && !refreshedAccount {
		// Account model lists refresh independently and retain their saved lists on failure.
		_ = ada.RefreshSubscriptionModels(ctx, cfg)
	}
	if ctx.Err() == context.Canceled {
		return 130
	}
	rows := ada.ModelChoices(cfg, query, all)
	if len(rows) == 0 {
		fmt.Fprintln(stderr, "no models match (providers with a key in the environment are shown by default; --all for everything)")
		return 1
	}
	if _, err := fmt.Fprintf(out, "%-46s %-20s %8s %8s %16s  \n", "MODEL", "API", "CONTEXT", "MAX OUT", "$/MTok in/out"); err != nil {
		return 1
	}
	for _, row := range rows {
		price := "-"
		if cost := row.Spec.Cost; cost.Input > 0 || cost.Output > 0 {
			amount := ada.FormatDecimal(cost.Input, 2) + "/" + ada.FormatDecimal(cost.Output, 2)
			// The original table formats prices into a 48-byte buffer.
			if len(amount) <= 48 {
				price = amount
			}
		}
		var details string
		if row.Spec.Reasoning {
			details += "reasoning "
		}
		if row.Spec.Images {
			details += "images "
		}
		if row.CredentialStatus != "" {
			details += "(" + row.CredentialStatus + ")"
		}
		if row.ID == cfg.Model {
			details += " ← current"
		}
		padding := strings.Repeat(" ", max(0, 46-len(row.ID)))
		if _, err := fmt.Fprintf(out, "%s%s %-20s %8s %8s %16s  %s\n", row.ID, padding, row.Spec.API, ada.HumanTokens(row.Spec.Context), ada.HumanTokens(row.Spec.MaxOutput), price, details); err != nil {
			return 1
		}
	}
	if !all && query == "" {
		fmt.Fprintln(stderr, terminalDim+"(showing providers with credentials; `ada models <query>` searches everything, --all lists all)"+terminalReset)
	}
	return 0
}
