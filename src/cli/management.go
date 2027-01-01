package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

type management struct {
	options
	ctx         context.Context
	k           *ada.Kernel
	out, stderr io.Writer
}

func (m management) scope() string {
	if m.all {
		return ""
	}
	return m.k.CWD
}

func (m management) export() error {
	format := "markdown"
	if m.output == "json" {
		format = "json"
	} else if len(m.args) == 2 {
		format = m.args[1]
	}
	text, err := m.k.ExportSession(m.args[0], format)
	if err == nil {
		_, err = fmt.Fprintln(m.out, text)
	}
	return err
}

func (m management) branch() error {
	var target string
	if len(m.args) == 2 {
		target = m.args[1]
	}
	next, err := m.k.Branch(m.ctx, m.args[0], target, m.command == "clone", false)
	if err == nil {
		fmt.Fprintln(m.out, next.ID)
	}
	return err
}

func (m management) waits() error {
	waits, err := m.k.Store.Waiting(m.ctx)
	if err != nil {
		return err
	}
	if m.output == "json" {
		return json.NewEncoder(m.out).Encode(waits)
	}
	for _, w := range waits {
		fmt.Fprintln(m.out, w["sessionId"], plain(wire.Str(w["reason"])), plain(wire.Str(w["until"])))
	}
	return nil
}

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

func (m management) sessions() error {
	if m.live {
		return liveSessions(m.k, m.scope(), m.out, m.output == "json")
	}
	rows, err := m.k.Store.Recent(m.scope(), 30)
	if err != nil {
		return err
	}
	if m.output != "json" {
		listSessions(rows, m.out, m.stderr)
		return nil
	}
	items := make([]map[string]any, 0, len(rows))
	for _, s := range rows {
		items = append(items, map[string]any{"id": s.ID, "cwd": m.k.Config.Redact(s.CWD), "title": m.k.Config.Redact(s.Title), "head": s.Head, "events": s.Events, "created_ns": s.Created, "last_activity_ns": s.LastActivity})
	}
	return json.NewEncoder(m.out).Encode(items)
}

func (m management) cleanSessions() error {
	result, err := m.k.Store.Clean(m.ctx, m.scope(), m.clean)
	if err != nil {
		return err
	}
	if m.output == "json" {
		return json.NewEncoder(m.out).Encode(result)
	}
	for _, id := range result.Sessions {
		fmt.Fprintln(m.out, plain(id))
	}
	action := "Deleted"
	if result.Preview {
		action = "Would delete"
	}
	fmt.Fprintf(m.out, "%s %d conversations and %d child sessions. Skipped %d protected conversations.\n", action, len(result.Sessions), result.Children, result.Skipped)
	if result.Preview && len(result.Sessions) > 0 {
		fmt.Fprintln(m.out, "Run again with --delete to delete them.")
	}
	return nil
}

func (m management) log() error {
	id := m.session
	if len(m.args) > 0 {
		id = m.args[0]
	}
	if m.output != "json" {
		return printTree(m.k.Store, m.scope(), id, m.out)
	}
	s, err := resolveSession(m.k.Store, m.scope(), id)
	if err != nil {
		return err
	}
	tree, err := m.k.Store.TreeData(s)
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(tree.Events))
	for _, e := range tree.Events {
		items = append(items, map[string]any{"id": e.ID, "parent": e.Parent, "kind": e.Kind, "on_branch": tree.OnHead[e.ID], "summary": m.k.Config.Redact(ada.EventSummaryWithLimit(e, 120))})
	}
	children := make([]string, 0, len(tree.Children))
	for _, c := range tree.Children {
		children = append(children, c.ID)
	}
	return json.NewEncoder(m.out).Encode(map[string]any{"session_id": s.ID, "head": s.Head, "events": items, "children": children})
}
