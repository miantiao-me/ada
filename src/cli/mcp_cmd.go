package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	ada "github.com/miantiao-me/ada/src"
	"github.com/miantiao-me/ada/src/wire"
)

func (m management) mcpList() error {
	if m.output == "json" {
		return json.NewEncoder(m.out).Encode(m.k.MCPServers())
	}
	m.k.MCPList(m.out)
	return nil
}

func runMCPCommand(ctx context.Context, k *ada.Kernel, opt options, out io.Writer, fail func(error) int) int {
	command, args := opt.subcommand, opt.args
	var result wire.Object
	var err error
	switch command {
	case "login":
		if err := k.MCPLogin(ctx, args[0], strings.Fields(opt.scopes), out); err != nil {
			return fail(fmt.Errorf("login failed: %w", err))
		}
		return 0
	case "logout":
		removed, err := k.MCPLogout(args[0])
		if err != nil {
			return fail(err)
		}
		if !removed {
			fmt.Fprintf(out, "%s has no stored OAuth tokens\n", args[0])
			return 1
		}
		fmt.Fprintf(out, "removed the stored OAuth tokens of %s\n", args[0])
		return 0
	case "resources", "prompts":
		var server string
		if len(args) == 1 {
			server = args[0]
		}
		result, err = k.MCPListItems(ctx, command, server)
	case "read":
		result, err = k.MCPRead(ctx, args[0], args[1])
	case "prompt":
		result, err = k.MCPPrompt(ctx, args[0], args[1], args[2:])
	default:
		return fail(fmt.Errorf("unknown MCP command %q", command))
	}
	if err != nil {
		return fail(err)
	}
	encoded, err := wire.EncodeJSON(mcpCommandJSON(command, result))
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(out, wire.EscapeJSONControls(string(encoded)))
	return 0
}

func mcpCommandJSON(command string, result wire.Object) any {
	switch command {
	case "prompts":
		rows := result[command].([]wire.Object)
		prompts := make([]json.RawMessage, 0, len(rows))
		for _, row := range rows {
			arguments := row["arguments"].([]wire.Object)
			ordered := make([]json.RawMessage, 0, len(arguments))
			for _, argument := range arguments {
				ordered = append(ordered, orderedMCPJSON(argument, "name", "description", "required"))
			}
			row["arguments"] = ordered
			prompts = append(prompts, orderedMCPJSON(row, "server", "name", "description", "arguments"))
		}
		result[command] = prompts
		return orderedMCPJSON(result, command, "errors")
	case "resources":
		rows := result[command].([]wire.Object)
		resources := make([]json.RawMessage, 0, len(rows))
		for _, row := range rows {
			resources = append(resources, orderedMCPJSON(row, "server", "uri", "name", "description", "mimeType"))
		}
		result[command] = resources
		return orderedMCPJSON(result, command, "errors")
	case "prompt":
		return orderedMCPJSON(result, "messages", "images")
	default:
		return result
	}
}

func orderedMCPJSON(value wire.Object, fields ...string) json.RawMessage {
	var out strings.Builder
	out.WriteByte('{')
	for i, field := range fields {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(wire.JSON(field))
		out.WriteByte(':')
		out.WriteString(wire.JSON(value[field]))
	}
	out.WriteByte('}')
	return json.RawMessage(out.String())
}
