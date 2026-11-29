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

const mcpUsage = `usage:
  ada mcp list                         configured servers: transport, catalog cache, auth
  ada mcp login <server> [--scope <s>] authorize an HTTP server with OAuth (opens a browser;
                                      ADA_NO_BROWSER=1 only prints the URL)
  ada mcp logout <server>              forget a server's stored OAuth tokens
  ada mcp resources [server]           list resources (JSON)
  ada mcp read <server> <uri>          read a resource (JSON)
  ada mcp prompts                      list prompts (JSON)
  ada mcp prompt <server> <name> [arg=value ...]
                                      expand a prompt (JSON)
`

func isMCPHelp(command string) bool {
	return command == "help" || command == "-h" || command == "--help"
}

func runMCPCommand(ctx context.Context, k *ada.Kernel, args []string, out, stderr io.Writer, fail func(error) int) int {
	command := "list"
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	if isMCPHelp(command) {
		io.WriteString(out, mcpUsage)
		return 0
	}
	bad := func() int {
		io.WriteString(stderr, mcpUsage)
		return 2
	}
	var result wire.Object
	var err error
	switch command {
	case "list":
		k.MCPList(out)
		return 0
	case "login":
		var name, scopes string
		for i := 0; i < len(args); i++ {
			switch option := args[i]; {
			case option == "--scope" || option == "--scopes":
				i++
				if i == len(args) {
					return bad()
				}
				scopes = args[i]
			case strings.HasPrefix(option, "--scope="):
				scopes = strings.TrimPrefix(option, "--scope=")
			case name == "":
				name = option
			default:
				return bad()
			}
		}
		if name == "" {
			return bad()
		}
		if err := k.MCPLogin(ctx, name, strings.Fields(scopes), out); err != nil {
			return fail(fmt.Errorf("login failed: %w", err))
		}
		return 0
	case "logout":
		if len(args) != 1 {
			return bad()
		}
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
		if len(args) > 1 || command == "prompts" && len(args) != 0 {
			return bad()
		}
		var server string
		if len(args) == 1 {
			server = args[0]
		}
		result, err = k.MCPListItems(ctx, command, server)
	case "read":
		if len(args) != 2 {
			return bad()
		}
		result, err = k.MCPRead(ctx, args[0], args[1])
	case "prompt":
		if len(args) < 2 {
			return bad()
		}
		for _, arg := range args[2:] {
			if !strings.Contains(arg, "=") {
				return bad()
			}
		}
		result, err = k.MCPPrompt(ctx, args[0], args[1], args[2:])
	default:
		fmt.Fprintf(stderr, "ada mcp: unknown subcommand \"%s\"\n", plain(ada.Redact(command)))
		return bad()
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
