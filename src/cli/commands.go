package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	ada "github.com/miantiao-me/ada/src"
)

func listSessions(store *ada.Store, cwd string, out, stderr io.Writer) error {
	rows, err := store.Recent(cwd, 30)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		fmt.Fprintln(stderr, "no sessions yet")
	}
	for _, s := range rows {
		title := ""
		if utf8.ValidString(s.Title) {
			title = lineLabel(s.Title, 40)
		}
		fmt.Fprintf(out, "%s  %s  %+4d events  %s%s  %s\n", s.ID, formatDate(s.LastActivity), s.Events, title, strings.Repeat(" ", max(0, 40-ansi.StringWidth(title))), s.CWD)
	}
	return nil
}

func formatDate(ns int64) string {
	return time.Unix(0, max(0, ns)).UTC().Format("2006-01-02")
}

func resolveSession(store *ada.Store, cwd, id string) (ada.Session, error) {
	if id != "" {
		s, err := store.Session(id)
		if errors.Is(err, ada.ErrNotFound) {
			return ada.Session{}, errors.New("no such session")
		}
		return s, err
	}
	rows, err := store.Recent(cwd, 1)
	if err != nil {
		return ada.Session{}, err
	}
	if len(rows) == 0 {
		return ada.Session{}, errors.New("no such session")
	}
	return rows[0], nil
}

func printTree(store *ada.Store, cwd, id string, out io.Writer) error {
	s, err := resolveSession(store, cwd, id)
	if err != nil {
		return err
	}
	tree, err := store.Tree(s)
	if err == nil {
		fmt.Fprint(out, tree)
	}
	return err
}

func checkpoint(ctx context.Context, k *ada.Kernel, args []string, db string, out, stderr io.Writer) error {
	switch args[0] {
	case "export":
		s, err := resolveSession(k.Store, k.CWD, args[1])
		if err != nil {
			return err
		}
		p, err := k.Store.Checkpoint(s.ID)
		if err != nil {
			return err
		}
		data, err := p.MarshalJSON()
		if err != nil {
			return err
		}
		if len(args) < 3 {
			_, err := out.Write(data)
			return err
		}
		path := args[2]
		if runtime.GOOS == "windows" && path == "" {
			path = "."
		}
		// Preserve parent components so both operations follow symlinks before resolving "..".
		dir, _ := filepath.Split(strings.TrimRightFunc(path, func(r rune) bool { return r == '/' || r == filepath.Separator }))
		if dir != "" {
			_ = os.MkdirAll(dir, 0700)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			return fmt.Errorf("write failed: %w", ada.FileErrorReason(err))
		}
		fmt.Fprintf(stderr, "exported %s → %s (%d bytes)\n", s.ID, args[2], len(data))
	case "import":
		data, err := readCheckpointFile(args[1])
		if err != nil {
			return fmt.Errorf("read failed: %s", args[1])
		}
		var p ada.Checkpoint
		if err := json.Unmarshal(data, &p); err != nil {
			switch {
			case errors.Is(err, ada.ErrCheckpointSessionID):
				return errors.New("NoSessionId")
			case errors.Is(err, ada.ErrInvalidCheckpoint), !json.Valid(data):
				return errors.New("not an ada checkpoint")
			default:
				return err
			}
		}
		id, err := k.Store.ImportAt(ctx, p, k.CWD)
		if errors.Is(err, ada.ErrInvalidCheckpoint) {
			return errors.New("not an ada checkpoint")
		}
		if err != nil {
			return err
		}
		message := "imported " + plain(id)
		if command := sessionResumeCommand(db, id); command != "" {
			message += " — resume with: " + command
		}
		fmt.Fprintln(out, message)
	}
	return nil
}

func validResumeArg(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl)
}

func sessionResumeArgs(db, id string) []string {
	if db == "" || db == ":memory:" || id == "" || strings.HasPrefix(id, "-") || !validResumeArg(id) {
		return nil
	}
	exe, err := os.Executable()
	if err != nil || !filepath.IsAbs(exe) || !validResumeArg(exe) {
		return nil
	}
	args := []string{exe}
	if db != ada.DefaultDB() || os.Getenv("ADA_DB") != "" {
		// The store was opened relative to the launch directory. /resume can switch projects.
		if !filepath.IsAbs(db) {
			cwd, err := os.Getwd()
			if err != nil {
				return nil
			}
			db = ada.HostWorkspacePath(cwd, db)
		}
		if !validResumeArg(db) {
			return nil
		}
		args = append(args, "--db", db)
	}
	return append(args, "-s", id)
}

func sessionResumeCommand(db, id string) string {
	args := sessionResumeArgs(db, id)
	if len(args) == 0 {
		return ""
	}
	for i := 0; i < len(args); i += 2 {
		args[i] = quoteResumeArg(args[i])
	}
	if runtime.GOOS == "windows" {
		args[0] = "& " + args[0]
	}
	return strings.Join(args, " ")
}

func quoteResumeArg(value string) string {
	replacement := "'\\''"
	if runtime.GOOS == "windows" {
		replacement = "''"
	}
	return "'" + strings.ReplaceAll(value, "'", replacement) + "'"
}

func readCheckpointFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const limit = 1 << 30
	const limitError = "checkpoint exceeds 1 GiB"
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// Ada rejects a checkpoint whose size equals the read limit.
	if info.Mode().IsRegular() && info.Size() >= limit {
		return nil, errors.New(limitError)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if len(data) >= limit {
		return nil, errors.New(limitError)
	}
	return data, err
}

func listModels(ctx context.Context, cfg ada.Config, opt options, out, stderr io.Writer) int {
	query := strings.Join(opt.args, " ")
	all, refresh, structured := opt.all, opt.refresh, opt.output == "json"
	if !refresh {
		cfg = cfg.WithModelCatalog()
	}
	provider, _, _ := strings.Cut(ada.ASCIILower(query), "/")
	var refreshedAccount bool
	if cfg.ExternalProvider(provider) {
		if err := cfg.RefreshExternal(ctx, provider, ""); err != nil {
			fmt.Fprintln(stderr, "ada:", err)
			if refresh {
				return 1
			}
		}
		refreshedAccount = true
	}
	gateway := ada.IsGatewayLogin(provider)
	if gateway || (refresh && provider != "" && ada.SubscriptionID(provider) == provider) {
		var err error
		refreshedAccount, err = ada.RefreshSignedInModels(ctx, cfg.WithModelCatalog(), provider)
		if ctx.Err() == context.Canceled {
			return 130
		}
		if err != nil {
			fmt.Fprintln(stderr, "ada: could not refresh the "+provider+" model list:", ada.Redact(err.Error()))
			if refresh {
				return 1
			}
		}
	}
	if !gateway && !refreshedAccount && (refresh || !cfg.HasModelCatalog()) {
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
	if refresh && !gateway && !refreshedAccount {
		// Account model lists refresh independently and retain their saved lists on failure.
		_ = ada.RefreshSubscriptionModels(ctx, cfg)
	}
	if ctx.Err() == context.Canceled {
		return 130
	}
	rows := ada.ModelChoices(cfg, query, all)
	if structured {
		items := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			items = append(items, map[string]any{"id": row.ID, "api": row.Spec.API, "context": row.Spec.Context, "max_output": row.Spec.MaxOutput, "reasoning": row.Spec.Reasoning, "images": row.Spec.Images, "pdf": row.Spec.PDF, "audio": row.Spec.Audio, "tools": !row.Spec.NoTools, "efforts": row.Spec.Efforts, "cost": row.Spec.Cost, "current": row.ID == cfg.Model})
		}
		if err := json.NewEncoder(out).Encode(items); err != nil || len(items) == 0 {
			return 1
		}
		return 0
	}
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
		padding := strings.Repeat(" ", max(0, 46-ansi.StringWidth(row.ID)))
		if _, err := fmt.Fprintf(out, "%s%s %-20s %8s %8s %16s  %s\n", row.ID, padding, row.Spec.API, ada.HumanTokens(row.Spec.Context), ada.HumanTokens(row.Spec.MaxOutput), price, details); err != nil {
			return 1
		}
	}
	if !all && query == "" {
		fmt.Fprintln(stderr, terminalDim+"(showing providers with credentials; `ada models <query>` searches everything, --all lists all)"+terminalReset)
	}
	return 0
}
