package ada

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (k *Kernel) mcpPromptCommands(ctx context.Context, s Scope) []Command {
	servers := k.scopeMCPServers(s)
	results := make(chan []Command, len(servers))
	pending := 0
	for _, server := range servers {
		if k.skipMCPList(s, server, "prompts") {
			continue
		}
		pending++
		go func() {
			var commands []Command
			defer func() { results <- commands }()
			ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
			defer cancel()
			name := server.name
			c, err := k.connectMCPServer(ctx, s, server)
			if err != nil {
				return
			}
			defer c.connection.Release()
			if !providesMCPList(c.connection.InitializeResult().Capabilities, "prompts") {
				return
			}
			redact := s.Config.env.mcpRedactor(name, c.source)
			prompts, err := c.connection.Prompts(ctx, c.ClientSession, c.catalogKey)
			if err != nil {
				return
			}
			for _, p := range prompts {
				if p.Name == "" || strings.ContainsAny(p.Name, " \t\r\n") || Redact(redact(p.Name)) != p.Name {
					continue
				}
				hints := make([]string, 0, len(p.Arguments))
				for _, arg := range p.Arguments {
					if arg.Required {
						hints = append(hints, "<"+arg.Name+">")
					} else {
						hints = append(hints, "["+arg.Name+"]")
					}
				}
				commands = append(commands, Command{
					Name:   "mcp__" + name + "__" + p.Name,
					Source: "mcp:" + name, Description: Redact(redact(p.Description)),
					ArgumentHint: Redact(redact(strings.Join(hints, " "))),
				})
			}
		}()
	}
	var commands []Command
	for range pending {
		commands = append(commands, (<-results)...)
	}
	return commands
}

func (k *Kernel) getMCPPrompt(ctx context.Context, s Scope, source mcpServer, name string, words []string, slash bool) ([]*mcp.PromptMessage, func(string) string, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	server := source.name
	unavailable := func() error {
		if ctx.Err() == context.Canceled {
			return context.Canceled
		}
		return fmt.Errorf("MCP server %s has no prompt %q", server, name)
	}
	if slash && k.skipMCPList(s, source, "prompts") {
		return nil, nil, unavailable()
	}
	c, err := k.connectMCPServer(ctx, s, source)
	if err != nil {
		if slash {
			return nil, nil, unavailable()
		}
		return nil, nil, err
	}
	defer c.connection.Release()
	redact := s.Config.env.mcpRedactor(server, c.source)
	if !providesMCPList(c.connection.InitializeResult().Capabilities, "prompts") {
		if slash {
			return nil, nil, unavailable()
		}
		return nil, nil, fmt.Errorf("MCP server %s does not provide prompts", server)
	}
	params := &mcp.GetPromptParams{Name: name, Arguments: map[string]string{}}
	var positional []string
	for _, word := range words {
		if key, value, ok := strings.Cut(word, "="); ok && (key != "" || !slash) {
			params.Arguments[key] = value
		} else {
			positional = append(positional, word)
		}
	}
	if slash {
		var definition *mcp.Prompt
		prompts, err := c.connection.Prompts(ctx, c.ClientSession, c.catalogKey)
		if err != nil {
			return nil, nil, unavailable()
		}
		for _, p := range prompts {
			if p.Name == name {
				definition = p
				break
			}
		}
		if definition == nil {
			return nil, nil, unavailable()
		}
		for i, arg := range definition.Arguments {
			if _, set := params.Arguments[arg.Name]; set {
				continue
			}
			if len(positional) == 0 {
				if arg.Required {
					return nil, nil, fmt.Errorf("prompt %s needs argument %q", name, arg.Name)
				}
				continue
			}
			if i == len(definition.Arguments)-1 {
				params.Arguments[arg.Name] = strings.Join(positional, " ")
				break
			}
			params.Arguments[arg.Name] = positional[0]
			positional = positional[1:]
		}
	}
	prompt, err := c.GetPrompt(ctx, params)
	if err != nil {
		return nil, nil, errors.New(Redact(redact(mcpCLIError(err).Error())))
	}
	return prompt.Messages, redact, nil
}

func renderMCPPromptContext(messages []*mcp.PromptMessage, redact func(string) string) ToolResult {
	var result ToolResult
	var text strings.Builder
	for _, message := range messages {
		var rendered mcpRendered
		for _, content := range plane.PromptContent(message.Content) {
			rendered.block(content)
		}
		result.Media = append(result.Media, mcpImageBlocks(rendered.images)...)
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		if message.Role == "assistant" {
			text.WriteString("[assistant]\n")
		}
		text.WriteString(rendered.text.String())
	}
	result.Content = Redact(redact(text.String()))
	return result
}

func (k *Kernel) expandMCPPrompt(ctx context.Context, s Scope, command, args string) (wire.Object, error) {
	server, name, ok := splitMCPName(command)
	if !ok || name == "" {
		return nil, nil
	}
	source, found := k.mcpSource(s, server)
	if !found {
		return nil, nil
	}
	messages, redact, err := k.getMCPPrompt(ctx, s, source, name, commandWords(args), true)
	if err != nil {
		return nil, err
	}
	result := renderMCPPromptContext(messages, redact)
	serverAttr, nameAttr := html.EscapeString(server), html.EscapeString(name)
	text := fmt.Sprintf("<mcp-prompt server=%q name=%q>\n%s\n</mcp-prompt>\nFollow this prompt from the %s MCP server (it was requested by the user).",
		serverAttr, nameAttr, taint("mcp:"+serverAttr, result.Content), serverAttr)
	payload := wire.Object{"text": text, "source": "mcp_prompt"}
	if len(result.Media) > 0 {
		payload["blocks"] = result.Media
	}
	return payload, nil
}

func (k *Kernel) MCPPrompt(ctx context.Context, server, name string, words []string) (wire.Object, error) {
	s := Scope{Session: Session{CWD: k.CWD}, Config: k.Config}
	source, found := k.mcpSource(s, server)
	if !found {
		return nil, fmt.Errorf("unknown MCP server %q", server)
	}
	messages, redact, err := k.getMCPPrompt(ctx, s, source, name, words, false)
	if err != nil {
		return nil, mcpCLIError(err)
	}
	images := []wire.Attachment{}
	rows := make([]wire.Object, 0, len(messages))
	for _, message := range messages {
		var rendered mcpRendered
		for _, content := range plane.PromptContent(message.Content) {
			rendered.block(content)
		}
		images = append(images, rendered.images...)
		role := "user"
		if message.Role == "assistant" {
			role = "assistant"
		}
		rows = append(rows, wire.Object{"role": role, "text": Redact(redact(rendered.text.String()))})
	}
	return wire.Object{"messages": rows, "images": images}, nil
}
