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
	deep, areas := opt.deep, opt.args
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
	if report.Status == "error" {
		return 1
	}
	return 0
}

func liveSessions(k *ada.Kernel, cwd string, out io.Writer, structured bool) error {
	rows, err := k.LiveSessions()
	if err != nil {
		return err
	}
	if cwd != "" {
		rows = slices.DeleteFunc(rows, func(s ada.LiveSession) bool { return s.CWD != cwd })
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

func sessionJSON(k *ada.Kernel, cwd string, out io.Writer) error {
	rows, err := k.Store.Recent(cwd, 30)
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(rows))
	for _, s := range rows {
		items = append(items, map[string]any{"id": s.ID, "cwd": k.Config.Redact(s.CWD), "title": k.Config.Redact(s.Title), "head": s.Head, "events": s.Events, "created_ns": s.Created, "last_activity_ns": s.LastActivity})
	}
	return json.NewEncoder(out).Encode(items)
}

func logJSON(k *ada.Kernel, cwd, id string, out io.Writer) error {
	s, err := resolveSession(k.Store, cwd, id)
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
