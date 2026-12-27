package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	ada "github.com/miantiao-me/ada/src"
)

func runDoctor(ctx context.Context, k *ada.Kernel, opt options, out, stderr io.Writer) int {
	deep := slices.Contains(opt.args, "--deep")
	areas := slices.DeleteFunc(opt.args, func(name string) bool { return name == "--deep" })
	if len(areas) == 0 && !deep && opt.output == "text" {
		cfg := k.Config
		if err := cfg.CheckLocalModel(); err != nil {
			fmt.Fprintln(stderr, "ada:", cfg.Redact(err.Error()))
			return 1
		}
	}
	report, err := k.Diagnose(ctx, opt.db, areas, deep)
	if err != nil {
		fmt.Fprintln(stderr, "ada:", k.Config.Redact(err.Error()))
		return 2
	}
	if opt.output == "json" {
		err = json.NewEncoder(out).Encode(report)
	} else {
		err = report.WriteText(out)
	}
	if ctx.Err() != nil {
		return 130
	}
	if err != nil {
		return 1
	}
	// Preserve the historical, informational doctor invocation for scripts.
	if report.Status == "error" {
		if len(areas) == 0 && !deep && opt.output == "text" {
			for _, d := range report.Checks {
				if d.Status != "error" {
					continue
				}
				if d.Name != "mcp" {
					return 1
				}
				fmt.Fprintln(out, "plugins     not started: invalid MCP configuration")
			}
			return 0
		}
		return 1
	}
	return 0
}

func liveSessions(k *ada.Kernel, out io.Writer, structured bool) error {
	rows, err := k.LiveSessions()
	if err != nil {
		return err
	}
	if structured {
		return json.NewEncoder(out).Encode(rows)
	}
	for _, row := range rows {
		if _, err := fmt.Fprintf(out, "%s  %d  %-8s  %s  %s\n", row.ID, row.PID, row.State, plain(row.CWD), row.Parent); err != nil {
			return err
		}
	}
	return nil
}

func sessionJSON(k *ada.Kernel, out io.Writer) error {
	rows, err := k.Store.List("", "", 30)
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(rows))
	for _, s := range rows {
		items = append(items, map[string]any{"id": s.ID, "cwd": k.Config.Redact(s.CWD), "title": k.Config.Redact(s.Title), "head": s.Head, "events": s.Events, "created_ns": s.Created, "last_activity_ns": s.LastActivity})
	}
	return json.NewEncoder(out).Encode(items)
}

func logJSON(k *ada.Kernel, id string, out io.Writer) error {
	s, err := resolveSession(k.Store, id)
	if err != nil {
		return err
	}
	tree, err := k.Store.TreeData(s)
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(tree.Events))
	for _, e := range tree.Events {
		items = append(items, map[string]any{"id": e.ID, "parent": e.Parent, "kind": e.Kind, "on_branch": tree.OnHead[e.ID], "summary": k.Config.Redact(ada.EventSummaryWithLimit(e, 120))})
	}
	children := make([]string, 0, len(tree.Children))
	for _, c := range tree.Children {
		children = append(children, c.ID)
	}
	return json.NewEncoder(out).Encode(map[string]any{"session_id": s.ID, "head": s.Head, "events": items, "children": children})
}
