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

func rewindOptions(args []string) (target string, files, force bool) {
	files = true
	for _, arg := range args {
		switch arg {
		case "--no-files":
			files = false
		case "--force":
			force = true
		default:
			target = arg
		}
	}
	return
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

func checkpoint(ctx context.Context, k *ada.Kernel, args []string, db string, out, stderr io.Writer) error {
	switch args[0] {
	case "export":
		s, err := resolveSession(k.Store, args[1])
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
		if command := sessionResumeCommand(k.CWD, db, id); command != "" {
			message += " — resume with: " + command
		}
		fmt.Fprintln(out, message)
	}
	return nil
}

func sessionResumeCommand(cwd, db, id string) string {
	if db == "" || db == ":memory:" || id == "" || strings.HasPrefix(id, "-") {
		return ""
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	command := quoteResumeArg(exe)
	session := quoteResumeArg(id)
	if command == "" || session == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		command = "& " + command
	}
	if db != ada.DefaultDB() || os.Getenv("ADA_DB") != "" {
		path := quoteResumeArg(ada.HostWorkspacePath(cwd, db))
		if path == "" {
			return ""
		}
		command += " --db " + path
	}
	return command + " -s " + session
}

func quoteResumeArg(value string) string {
	if !utf8.ValidString(value) || strings.ContainsFunc(value, unicode.IsControl) {
		return ""
	}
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

func listModels(ctx context.Context, cfg ada.Config, args []string, out, stderr io.Writer, structured bool) int {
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
